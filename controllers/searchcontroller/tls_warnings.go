package searchcontroller

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
)

const (
	maxTLSWarnings       = 20
	tlsFindingLogMessage = "TLS check finding not reported in status"
	c10ManagedLBWarning  = "TLS: spec.security.tls is enabled but the source MongoDB does not use TLS; the managed load balancer cannot start. Enable TLS on the source or remove spec.security.tls."
	fixRenew             = "Renew the certificate"
	fixPassword          = "Check the key password Secret" // #nosec G101 -- remediation text, not a credential
	fixCABundle          = "Provide a PEM bundle containing the CA certificate"
	fixSecretKeys        = `Create the Secret with "tls.crt" and "tls.key"` // #nosec G101 -- remediation text, not a credential
)

// tlsProblemFixes is the fix for each problem that certainly breaks Search; others are only logged.
var tlsProblemFixes = map[tls.ProblemCode]string{
	tls.ProblemExpired:                 fixRenew,
	tls.ProblemNotYetValid:             fixRenew,
	tls.ProblemUnknownAuthority:        "Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle",
	tls.ProblemMissingName:             "Add this name to the certificate's subject alternative names",
	tls.ProblemMissingEKU:              "Reissue the certificate with the required extended key usage",
	tls.ProblemKeyMismatch:             "Put the private key that belongs to this certificate in the Secret",
	tls.ProblemKeyUnparseable:          "Use an RSA, ECDSA or Ed25519 private key in PEM format",
	tls.ProblemLeafUnparseable:         "Reissue the certificate",
	tls.ProblemChainOther:              "Issue the certificate from the CA in the source CA bundle with a valid chain",
	tls.ProblemWrongPassword:           fixPassword,
	tls.ProblemEncryptedKeyNoPassword:  fixPassword,
	tls.ProblemEncryptedKeyUnsupported: "Use an unencrypted private key",
	tls.ProblemNoCertificate:           fixSecretKeys,
	tls.ProblemNoPrivateKey:            fixSecretKeys,
	tls.ProblemCANoCertificate:         fixCABundle,
	tls.ProblemCANoUsable:              fixCABundle,
	tls.ProblemCAContainsPrivateKey:    "Remove the private key from the CA bundle",
}

// tlsCheckResult's EarliestNotAfter is the earliest future NotAfter of the checked certificates.
type tlsCheckResult struct {
	Warnings         []status.Warning
	EarliestNotAfter time.Time
}

type tlsFindings struct {
	now              time.Time
	warnings         []status.Warning
	logOnly          []string
	earliestNotAfter time.Time
}

// add returns whether any problem became a warning.
func (f *tlsFindings) add(prefix string, problems []tls.Problem) bool {
	warned := false
	for _, p := range problems {
		fix, ok := tlsProblemFixes[p.Code]
		if !ok {
			f.logOnly = append(f.logOnly, prefix+p.Detail+".")
			continue
		}
		f.warnings = append(f.warnings, status.Warning(prefix+p.Detail+". "+fix+"."))
		warned = true
	}
	return warned
}

func (f *tlsFindings) observeNotAfter(certs ...*x509.Certificate) {
	for _, c := range certs {
		if c.NotAfter.After(f.now) && (f.earliestNotAfter.IsZero() || c.NotAfter.Before(f.earliestNotAfter)) {
			f.earliestNotAfter = c.NotAfter
		}
	}
}

// computeTLSWarnings warns about the problems in the plan's TLS Secrets and CA bundles that will
// certainly break Search, on each member cluster. Everything else is only logged.
func (r *MongoDBSearchReconcileHelper) computeTLSWarnings(ctx context.Context, log *zap.SugaredLogger, plan reconcilePlan, now time.Time) tlsCheckResult {
	certs, cas := r.tlsRequirements(plan)
	f := &tlsFindings{now: now}

	sourceRoots := map[int]*x509.CertPool{}
	for _, req := range cas {
		if roots := f.checkCA(ctx, log, req); roots != nil && req.Role == caRoleSource {
			sourceRoots[req.Cluster.Index] = roots
		}
	}
	for _, req := range certs {
		f.checkCert(ctx, log, req, sourceRoots[req.Cluster.Index])
	}
	if r.mdbSearch.IsTLSConfigured() && r.mdbSearch.IsLBModeManaged() && r.db.TLSConfig() == nil {
		f.warnings = append(f.warnings, c10ManagedLBWarning)
	}

	warnings := slices.Compact(slices.Sorted(slices.Values(f.warnings)))
	if extra := len(warnings) - maxTLSWarnings; extra > 0 {
		for _, w := range warnings[maxTLSWarnings:] {
			log.Infow(tlsFindingLogMessage, "finding", string(w))
		}
		warnings = append(warnings[:maxTLSWarnings], status.Warning(fmt.Sprintf("TLS: %d more TLS problems; see the operator log.", extra)))
	}
	for _, text := range slices.Compact(slices.Sorted(slices.Values(f.logOnly))) {
		log.Debugw(tlsFindingLogMessage, "finding", text)
	}

	return tlsCheckResult{Warnings: warnings, EarliestNotAfter: f.earliestNotAfter}
}

// checkCA returns the usable CAs, or nil when the bundle is missing, has a warning or has no usable
// CA, so that no chain is checked against it. The reconcile reports a missing OIDC CA.
func (f *tlsFindings) checkCA(ctx context.Context, log *zap.SugaredLogger, req caRequirement) *x509.CertPool {
	prefix := fmt.Sprintf("TLS: %s in %s %s (%s): ", req.Role, req.Ref.Kind, req.Ref.Name, req.Cluster.label())
	var data []byte
	var found bool
	var err error
	if req.Ref.Kind == watch.Secret {
		var s corev1.Secret
		s, err = req.Cluster.Client.GetSecret(ctx, req.Ref.Name)
		data, found = s.Data[req.Ref.Key]
	} else {
		var cm corev1.ConfigMap
		cm, err = req.Cluster.Client.GetConfigMap(ctx, req.Ref.Name)
		var text string
		text, found = cm.Data[req.Ref.Key]
		data = []byte(text)
	}
	switch {
	case err != nil && !apierrors.IsNotFound(err):
		log.Debugw("Skipping TLS check of CA bundle", "ref", req.Ref.Name, "error", err)
		return nil
	case !found:
		if req.Role == caRoleSource {
			detail := fmt.Sprintf("has no key %q", req.Ref.Key)
			if err != nil {
				detail = "was not found"
			}
			f.warnings = append(f.warnings, status.Warning(prefix+detail+". "+fixCABundle+"."))
		}
		return nil
	}

	usable, problems := tls.CheckCABundle(data, f.now)
	f.observeNotAfter(usable...)
	if f.add(prefix, problems) || len(usable) == 0 {
		return nil
	}
	pool := x509.NewCertPool()
	for _, c := range usable {
		pool.AddCert(c)
	}
	return pool
}

func (f *tlsFindings) checkCert(ctx context.Context, log *zap.SugaredLogger, req certRequirement, roots *x509.CertPool) {
	location := req.Cluster.label()
	if req.ShardName != "" {
		location += ", shard " + req.ShardName
	}
	prefix := fmt.Sprintf("TLS: %s certificate in Secret %s (%s): ", req.Role, req.Secret, location)
	// Envoy mounts tls.crt and tls.key directly, and nothing else reports its missing Secret. The
	// reconcile reports missing mongot Secrets, which may hold a combined tls.pem instead.
	envoy := req.Role == roleEnvoyServer || req.Role == roleEnvoyClient

	s, err := req.Cluster.Client.GetSecret(ctx, req.Secret)
	if apierrors.IsNotFound(err) {
		if envoy {
			f.warnings = append(f.warnings, status.Warning(prefix+"was not found. "+fixSecretKeys+"."))
		}
		return
	}
	if err != nil {
		log.Debugw("Skipping TLS check of certificate Secret", "secret", req.Secret, "error", err)
		return
	}

	certPEM, hasCrt := s.Data[corev1.TLSCertKey]
	keyPEM, hasKey := s.Data[corev1.TLSPrivateKeyKey]
	if !hasCrt || !hasKey {
		pem, hasPEM := s.Data["tls.pem"]
		if envoy || !hasPEM {
			if envoy {
				f.warnings = append(f.warnings, status.Warning(fmt.Sprintf("%sis missing %q or %q. %s.", prefix, corev1.TLSCertKey, corev1.TLSPrivateKeyKey, fixSecretKeys)))
			}
			return
		}
		certPEM, keyPEM = pem, pem
	}

	opts := tls.KeyPairOptions{AllowEncryptedKey: !envoy}
	if req.PasswordSecret.Name != "" {
		// A missing password Secret or key is already reported by the reconcile.
		pw, err := req.Cluster.Client.GetSecret(ctx, req.PasswordSecret)
		password, ok := pw.Data[KeyFilePasswordSecretKey]
		if err != nil || !ok {
			return
		}
		opts.Password, opts.HasPassword = password, true
	}

	kp, problems := tls.CheckKeyPair(certPEM, keyPEM, opts)
	f.add(prefix, problems)
	if kp == nil {
		return
	}
	f.observeNotAfter(kp.Leaf)
	f.observeNotAfter(kp.Intermediates...)
	f.add(prefix, tls.CheckValidity(kp.Leaf, f.now))
	// Go drops a certificate it cannot parse, but the verifier may still chain through it.
	if req.VerifyChain && roots != nil && !slices.ContainsFunc(problems, func(p tls.Problem) bool { return p.Code == tls.ProblemCertUnparseable }) {
		f.add(prefix, tls.CheckChain(kp, roots, f.now))
	}
	if req.Usage != x509.ExtKeyUsageAny {
		f.add(prefix, tls.CheckExtKeyUsage(kp.Leaf, req.Usage))
	}
	for _, name := range req.Names {
		f.add(prefix, tls.CheckHostname(kp.Leaf, name))
	}
}
