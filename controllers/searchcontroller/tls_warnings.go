package searchcontroller

import (
	"context"
	"crypto/x509"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
)

const maxTLSWarnings = 20

const (
	tlsFindingLogMessage = "TLS check finding not reported in status"
	c10ManagedLBWarning  = "TLS: spec.security.tls is enabled but the source MongoDB does not use TLS; the managed load balancer cannot start. Enable TLS on the source or remove spec.security.tls."
)

const (
	fixRenew    = "Renew the certificate"
	fixPassword = "Check the key password Secret" // #nosec G101 -- remediation text, not a credential
	fixCABundle = "Provide a PEM bundle containing the CA certificate"
)

var fixSecretKeys = fmt.Sprintf("Create the Secret with %q and %q", corev1.TLSCertKey, corev1.TLSPrivateKeyKey)

// problemPolicy is how a problem is rendered: the fix appended to its text, and whether it is
// only logged because it never certainly breaks the deployment.
type problemPolicy struct {
	fix     string
	logOnly bool
}

var tlsProblemPolicies = map[tls.ProblemCode]problemPolicy{
	tls.ProblemExpired:                 {fix: fixRenew},
	tls.ProblemNotYetValid:             {fix: fixRenew},
	tls.ProblemUnknownAuthority:        {fix: "Issue the certificate from the CA in the source CA bundle, or add its CA to that bundle"},
	tls.ProblemMissingName:             {fix: "Add this name to the certificate's subject alternative names"},
	tls.ProblemMissingEKU:              {fix: "Reissue the certificate with the required extended key usage"},
	tls.ProblemKeyMismatch:             {fix: "Put the private key that belongs to this certificate in the Secret"},
	tls.ProblemWrongPassword:           {fix: fixPassword},
	tls.ProblemEncryptedKeyNoPassword:  {fix: fixPassword},
	tls.ProblemEncryptedKeyUnsupported: {fix: "Use an unencrypted private key"},
	tls.ProblemNoCertificate:           {fix: fixSecretKeys},
	tls.ProblemNoPrivateKey:            {fix: fixSecretKeys},
	tls.ProblemCANoCertificate:         {fix: fixCABundle},
	tls.ProblemCANoUsable:              {fix: fixCABundle},
	tls.ProblemCAContainsPrivateKey:    {fix: "Remove the private key from the CA bundle"},
	tls.ProblemCertUnparseable:         {logOnly: true},
	tls.ProblemKeyUnparseable:          {logOnly: true},
	tls.ProblemUnknownKeyEncryption:    {logOnly: true},
	tls.ProblemPasswordTrailingNewline: {logOnly: true},
	tls.ProblemEmptyKeyPassword:        {logOnly: true},
	tls.ProblemChainOther:              {logOnly: true},
	tls.ProblemNoDNSNames:              {logOnly: true},
	tls.ProblemCAIgnoredCert:           {logOnly: true},
}

// tlsCheckResult holds the rendered status warnings. EarliestNotAfter is the earliest future
// NotAfter over the checked leaves and usable CA certs, zero if none.
type tlsCheckResult struct {
	Warnings         []status.Warning
	EarliestNotAfter time.Time
}

// tlsFindings accumulates rendered findings for one computeTLSWarnings call.
type tlsFindings struct {
	now              time.Time
	keyPairs         *keyPairPass
	warnings         []string
	logOnly          []string
	earliestNotAfter time.Time
}

// add renders each problem after prefix. certain is false when the verifier may not enforce the
// checked property, which makes every problem log-only. It returns whether any became a warning.
func (f *tlsFindings) add(prefix string, problems []tls.Problem, certain bool) bool {
	warned := false
	for _, p := range problems {
		policy := tlsProblemPolicies[p.Code]
		text := prefix + p.Detail + "."
		if policy.fix != "" {
			text += " " + policy.fix + "."
		}
		if certain && !policy.logOnly {
			f.warnings = append(f.warnings, text)
			warned = true
		} else {
			f.logOnly = append(f.logOnly, text)
		}
	}
	return warned
}

// missing reports a missing object or key, which always breaks the deployment.
func (f *tlsFindings) missing(prefix, detail, fix string) {
	f.warnings = append(f.warnings, prefix+detail+". "+fix+".")
}

func (f *tlsFindings) observeNotAfter(t time.Time) {
	if t.After(f.now) && (f.earliestNotAfter.IsZero() || t.Before(f.earliestNotAfter)) {
		f.earliestNotAfter = t
	}
}

// computeTLSWarnings reads the TLS Secrets and CA bundles the plan mounts, on each member cluster,
// and reports the problems that will certainly break Search. Everything else is only logged.
func (r *MongoDBSearchReconcileHelper) computeTLSWarnings(ctx context.Context, log *zap.SugaredLogger, plan reconcilePlan, now time.Time) tlsCheckResult {
	certs, cas := r.tlsRequirements(plan)
	f := &tlsFindings{now: now, keyPairs: startKeyPairPass(r.mdbSearch.UID)}

	sourceRoots := map[int]*x509.CertPool{}
	for _, req := range cas {
		if roots := f.checkCA(ctx, log, req); roots != nil && req.Role == caRoleSource {
			sourceRoots[req.Cluster.Index] = roots
		}
	}
	for _, req := range certs {
		f.checkCert(ctx, log, req, sourceRoots[req.Cluster.Index])
	}
	r.checkTLSCrossConfig(f)
	f.keyPairs.finish()

	warnings := slices.Compact(slices.Sorted(slices.Values(f.warnings)))
	if extra := len(warnings) - maxTLSWarnings; extra > 0 {
		f.logOnly = append(f.logOnly, warnings[maxTLSWarnings:]...)
		warnings = append(warnings[:maxTLSWarnings], fmt.Sprintf("TLS: %d more TLS problems; see the operator log.", extra))
	}
	for _, text := range slices.Compact(slices.Sorted(slices.Values(f.logOnly))) {
		log.Infow(tlsFindingLogMessage, "finding", text)
	}

	res := tlsCheckResult{EarliestNotAfter: f.earliestNotAfter}
	for _, w := range warnings {
		res.Warnings = append(res.Warnings, status.Warning(w))
	}
	return res
}

// checkCA checks one CA bundle and returns its pool, or nil when it is missing or has a
// warning-level problem, so chains are not checked against it.
func (f *tlsFindings) checkCA(ctx context.Context, log *zap.SugaredLogger, req caRequirement) *x509.CertPool {
	prefix := fmt.Sprintf("TLS: %s in %s %s (%s): ", req.Role, req.Ref.Kind, req.Ref.Name, req.Cluster.label())
	data, found, err := readCABundle(ctx, req)
	switch {
	case apierrors.IsNotFound(err):
		if req.ReportMissing {
			f.missing(prefix, "was not found", fixCABundle)
		}
		return nil
	case err != nil:
		log.Debugw("Skipping TLS check of CA bundle", "ref", req.Ref.Name, "error", err)
		return nil
	case !found:
		if req.ReportMissing {
			f.missing(prefix, fmt.Sprintf("has no key %q", req.Ref.Key), fixCABundle)
		}
		return nil
	}

	bundle, problems := tls.CheckCABundle(data, f.now)
	for _, c := range bundle.Usable {
		f.observeNotAfter(c.NotAfter)
	}
	if f.add(prefix, problems, true) {
		return nil
	}
	return bundle.Pool
}

func readCABundle(ctx context.Context, req caRequirement) ([]byte, bool, error) {
	if req.Ref.Kind == watch.Secret {
		s, err := req.Cluster.Client.GetSecret(ctx, req.Ref.Name)
		if err != nil {
			return nil, false, err
		}
		data, ok := s.Data[req.Ref.Key]
		return data, ok, nil
	}
	cm, err := req.Cluster.Client.GetConfigMap(ctx, req.Ref.Name)
	if err != nil {
		return nil, false, err
	}
	data, ok := cm.Data[req.Ref.Key]
	return []byte(data), ok, nil
}

// checkCert checks one cert Secret on its cluster. roots is that cluster's usable source CA
// pool; nil skips the chain check.
func (f *tlsFindings) checkCert(ctx context.Context, log *zap.SugaredLogger, req certRequirement, roots *x509.CertPool) {
	location := req.Cluster.label()
	if req.ShardName != "" {
		location += ", shard " + req.ShardName
	}
	prefix := fmt.Sprintf("TLS: %s certificate in Secret %s (%s): ", req.Role, req.Secret, location)

	s, err := req.Cluster.Client.GetSecret(ctx, req.Secret)
	if apierrors.IsNotFound(err) {
		if req.ReportMissing {
			f.missing(prefix, "was not found", fixSecretKeys)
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
		pem, ok := s.Data[tls.TLSSecretPemName]
		if !ok {
			if req.ReportMissing {
				f.missing(prefix, fmt.Sprintf("has neither %q/%q nor %q", corev1.TLSCertKey, corev1.TLSPrivateKeyKey, tls.TLSSecretPemName), fixSecretKeys)
			}
			return
		}
		certPEM, keyPEM = pem, pem
	}

	opts := tls.KeyPairOptions{AllowEncryptedKey: req.AllowEncryptedKey}
	passwordVersion := ""
	if req.PasswordSecret.Name != "" {
		// A missing password Secret or key is already reported by the reconcile.
		pw, err := req.Cluster.Client.GetSecret(ctx, req.PasswordSecret)
		if err != nil {
			return
		}
		password, ok := pw.Data[KeyFilePasswordSecretKey]
		if !ok {
			return
		}
		opts.Password, opts.HasPassword, passwordVersion = password, true, pw.ResourceVersion
	}

	kp, problems := f.keyPairs.check(req.Cluster.Index, s, passwordVersion, certPEM, keyPEM, opts)
	f.add(prefix, problems, true)
	if kp == nil {
		return
	}
	f.observeNotAfter(kp.Leaf.NotAfter)
	f.add(prefix, tls.CheckValidity(kp.Leaf, f.now), true)
	if roots != nil {
		// Go drops a certificate it cannot parse, but the verifier may still chain through it.
		chainCertain := req.ChainCertain && !slices.ContainsFunc(problems, func(p tls.Problem) bool { return p.Code == tls.ProblemCertUnparseable })
		f.add(prefix, tls.CheckChain(kp, roots, f.now), chainCertain)
	}
	f.add(prefix, tls.CheckExtKeyUsage(kp.Leaf, req.Usage), req.UsageCertain)
	for _, name := range req.Names {
		f.add(prefix, tls.CheckHostname(kp.Leaf, name.Host), name.Certain)
	}
}

// checkTLSCrossConfig reports search and source TLS settings that contradict each other.
func (r *MongoDBSearchReconcileHelper) checkTLSCrossConfig(f *tlsFindings) {
	search := r.mdbSearch
	sourceTLS := r.db.TLSConfig() != nil
	if search.IsTLSConfigured() && !sourceTLS {
		if search.IsLBModeManaged() {
			f.warnings = append(f.warnings, c10ManagedLBWarning)
		} else {
			f.logOnly = append(f.logOnly, "TLS: spec.security.tls is enabled but the source MongoDB does not use TLS.")
		}
	}
	if search.HasScramClientCert() && !sourceTLS {
		f.logOnly = append(f.logOnly, "TLS: spec.source.tls.clientCertificateSecretRef is set but the source MongoDB does not use TLS, so the client certificate is not used.")
	}
	if search.IsExternalMongoDBSource() && sourceTLS && !search.HasScramClientCert() && !search.IsX509Auth() {
		f.logOnly = append(f.logOnly, "TLS: the external source uses TLS but mongot has no client certificate configured.")
	}
}

type keyPairCacheKey struct {
	clusterIndex      int
	secret            types.NamespacedName
	allowEncryptedKey bool
}

type keyPairCacheEntry struct {
	uid             types.UID
	resourceVersion string
	passwordVersion string
	keyPair         *tls.KeyPair
	problems        []tls.Problem
}

// keyPairCache keeps CheckKeyPair results across reconciles, per MongoDBSearch UID. Each pass
// replaces the resource's entries with the ones it used, so Secrets it no longer references are
// dropped. The lock is held only to swap a resource's entries: decrypting a key can be slow and
// must not block reconciles of other resources.
var keyPairCache = struct {
	sync.Mutex
	byOwner map[types.UID]map[keyPairCacheKey]keyPairCacheEntry
}{byOwner: map[types.UID]map[keyPairCacheKey]keyPairCacheEntry{}}

// keyPairPass is one computeTLSWarnings call's view of keyPairCache: the entries the resource's
// previous pass stored, and the ones this pass used. A stored map is never modified.
type keyPairPass struct {
	owner    types.UID
	previous map[keyPairCacheKey]keyPairCacheEntry
	used     map[keyPairCacheKey]keyPairCacheEntry
}

func startKeyPairPass(owner types.UID) *keyPairPass {
	keyPairCache.Lock()
	defer keyPairCache.Unlock()
	return &keyPairPass{owner: owner, previous: keyPairCache.byOwner[owner], used: map[keyPairCacheKey]keyPairCacheEntry{}}
}

// finish stores the entries this pass used as the resource's entries.
func (p *keyPairPass) finish() {
	keyPairCache.Lock()
	defer keyPairCache.Unlock()
	if len(p.used) == 0 {
		delete(keyPairCache.byOwner, p.owner)
		return
	}
	keyPairCache.byOwner[p.owner] = p.used
}

// check returns the CheckKeyPair result, reusing a cached one while the Secret and its password
// Secret are unchanged.
func (p *keyPairPass) check(clusterIndex int, s corev1.Secret, passwordVersion string, certPEM, keyPEM []byte, opts tls.KeyPairOptions) (*tls.KeyPair, []tls.Problem) {
	// An object without a UID was never persisted, so its ResourceVersion does not identify its content.
	if s.UID == "" {
		return tls.CheckKeyPair(certPEM, keyPEM, opts)
	}
	key := keyPairCacheKey{clusterIndex: clusterIndex, secret: types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, allowEncryptedKey: opts.AllowEncryptedKey}
	e, ok := p.used[key]
	if !ok {
		e, ok = p.previous[key]
	}
	if !ok || e.uid != s.UID || e.resourceVersion != s.ResourceVersion || e.passwordVersion != passwordVersion {
		kp, problems := tls.CheckKeyPair(certPEM, keyPEM, opts)
		e = keyPairCacheEntry{uid: s.UID, resourceVersion: s.ResourceVersion, passwordVersion: passwordVersion, keyPair: kp, problems: problems}
	}
	p.used[key] = e
	return e.keyPair, e.problems
}
