package mdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/strings/slices"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/fcv"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

// RoleAppDB is the only supported value for spec.role, marking a MongoDB
// as the externally-managed Application Database for a MongoDBOpsManager resource.
const RoleAppDB = "AppDB"

type MongoDBValidator struct{}

var _ admission.CustomValidator = &MongoDBValidator{}

// ValidateCreate and ValidateUpdate should be the same if we intend to do this
// on every reconciliation as well
func (m *MongoDBValidator) ValidateCreate(_ context.Context, obj runtime.Object) (warnings admission.Warnings, err error) {
	mdb := obj.(*MongoDB)
	return standaloneDeprecationWarnings(mdb), mdb.ProcessValidationsOnReconcile(nil)
}

func (m *MongoDBValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (warnings admission.Warnings, err error) {
	mdb := newObj.(*MongoDB)
	return standaloneDeprecationWarnings(mdb), mdb.ProcessValidationsOnReconcile(oldObj.(*MongoDB))
}

// standaloneDeprecationWarnings surfaces the Standalone deprecation to kubectl clients through the admission response.
func standaloneDeprecationWarnings(mdb *MongoDB) admission.Warnings {
	if mdb.Spec.ResourceType == Standalone {
		return admission.Warnings{StandaloneDeprecationMessage}
	}
	return nil
}

// ValidateDelete does nothing as we assume validation on deletion is
// unnecessary
func (m *MongoDBValidator) ValidateDelete(_ context.Context, _ runtime.Object) (warnings admission.Warnings, err error) {
	return nil, nil
}

func replicaSetHorizonsRequireTLS(d DbCommonSpec) v1.ValidationResult {
	if len(d.Connectivity.ReplicaSetHorizons) > 0 && !d.IsSecurityTLSConfigEnabled() {
		return v1.ValidationError("TLS must be enabled in order to use replica set horizons")
	}
	return v1.ValidationSuccess()
}

func horizonsMustEqualMembers(ms MongoDbSpec) v1.ValidationResult {
	numHorizonMembers := len(ms.Connectivity.ReplicaSetHorizons)
	if numHorizonMembers > 0 && numHorizonMembers != ms.Members {
		return v1.ValidationError("Number of horizons must be equal to number of members in replica set")
	}
	return v1.ValidationSuccess()
}

func horizonDomainNamesMustBeValid(ms MongoDbSpec) v1.ValidationResult {
	for _, horizon := range ms.Connectivity.ReplicaSetHorizons {
		for _, address := range horizon {
			URL := url.URL{Host: address}
			errs := validation.IsDNS1123Subdomain(URL.Hostname())
			if len(errs) > 0 {
				return v1.ValidationError("Horizons must have valid domain names")
			}
		}
	}
	return v1.ValidationSuccess()
}

func deploymentsMustHaveTLSInX509Env(d DbCommonSpec) v1.ValidationResult {
	authSpec := d.Security.Authentication
	if authSpec == nil {
		return v1.ValidationSuccess()
	}
	if authSpec.IsX509Enabled() && !d.GetSecurity().IsTLSEnabled() {
		return v1.ValidationError("Cannot have a non-tls deployment when x509 authentication is enabled")
	}
	return v1.ValidationSuccess()
}

func deploymentsMustHaveAtLeastOneAuthModeIfAuthIsEnabled(d DbCommonSpec) v1.ValidationResult {
	authSpec := d.Security.Authentication
	if authSpec == nil {
		return v1.ValidationSuccess()
	}
	if authSpec.Enabled && len(authSpec.Modes) == 0 {
		return v1.ValidationError("Cannot enable authentication without modes specified")
	}
	return v1.ValidationSuccess()
}

func deploymentsMustHaveAgentModeInAuthModes(d DbCommonSpec) v1.ValidationResult {
	authSpec := d.Security.Authentication
	if authSpec == nil {
		return v1.ValidationSuccess()
	}
	if !authSpec.Enabled {
		return v1.ValidationSuccess()
	}

	if authSpec.Agents.Mode != "" && !IsAuthPresent(authSpec.Modes, authSpec.Agents.Mode) {
		return v1.ValidationError("Cannot configure an Agent authentication mechanism that is not specified in authentication modes")
	}
	return v1.ValidationSuccess()
}

// scramSha1AuthValidation performs the same validation as the Ops Manager does in
// https://github.com/10gen/mms/blob/107304ce6988f6280e8af069d19b7c6226c4f3ce/server/src/main/com/xgen/cloud/atm/publish/_public/svc/AutomationValidationSvc.java
func scramSha1AuthValidation(d DbCommonSpec) v1.ValidationResult {
	authSpec := d.Security.Authentication
	if authSpec == nil {
		return v1.ValidationSuccess()
	}
	if !authSpec.Enabled {
		return v1.ValidationSuccess()
	}

	if IsAuthPresent(authSpec.Modes, util.SCRAMSHA1) {
		if authSpec.Agents.Mode != util.MONGODBCR {
			return v1.ValidationError("Cannot configure SCRAM-SHA-1 without using MONGODB-CR in te Agent Mode")
		}
	}
	return v1.ValidationSuccess()
}

func oidcAuthValidators(db DbCommonSpec) []func(DbCommonSpec) v1.ValidationResult {
	validators := make([]func(DbCommonSpec) v1.ValidationResult, 0)
	if db.Security == nil || db.Security.Authentication == nil {
		return validators
	}

	authentication := db.Security.Authentication
	if !authentication.IsOIDCEnabled() {
		return validators
	}

	validators = append(validators, oidcAuthModeValidator(authentication))
	validators = append(validators, oidcAuthRequiresEnterprise)

	providerConfigs := authentication.OIDCProviderConfigs
	if len(providerConfigs) == 0 {
		return validators
	}

	validators = append(validators,
		oidcProviderConfigsUniqueNameValidation(providerConfigs),
		oidcProviderConfigsSingleWorkforceIdentityFederationValidation(providerConfigs),
		oidcProviderConfigUniqueIssuerURIValidation(providerConfigs),
	)

	for _, config := range providerConfigs {
		validators = append(validators,
			oidcProviderConfigIssuerURIValidator(config),
			oidcProviderConfigClientIdValidator(config),
			oidcProviderConfigRequestedScopesValidator(config),
			oidcProviderConfigAuthorizationTypeValidator(config),
		)
	}

	return validators
}

// oidcProviderConfigUniqueIssuerURIValidation is based on the documentation here:
// https://www.mongodb.com/docs/manual/reference/parameters/#oidcidentityproviders-fields
func oidcProviderConfigUniqueIssuerURIValidation(configs []OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(d DbCommonSpec) v1.ValidationResult {
		if len(configs) == 0 {
			return v1.ValidationSuccess()
		}

		// Check if version supports duplicate issuers (8.0+)
		versionParts := strings.Split(strings.TrimSuffix(d.Version, "-ent"), ".")
		supportsMultipleIssuerURIs := false
		if len(versionParts) >= 1 {
			major := versionParts[0]
			majorVersion, err := strconv.Atoi(major)
			if err == nil && majorVersion >= 8 {
				supportsMultipleIssuerURIs = true
			}
		}

		if supportsMultipleIssuerURIs {
			// Track issuer+audience combinations
			issuerAudienceCombos := make(map[string]string)
			for _, config := range configs {
				comboKey := config.IssuerURI + ":" + config.Audience
				if previousConfig, exists := issuerAudienceCombos[comboKey]; exists {
					return v1.ValidationWarning("OIDC provider configs %q and %q have duplicate IssuerURI and Audience combination",
						previousConfig, config.ConfigurationName)
				}
				issuerAudienceCombos[comboKey] = config.ConfigurationName
			}
		} else {
			// For older versions, require unique issuers
			uris := make(map[string]string)
			for _, config := range configs {
				if previousConfig, exists := uris[config.IssuerURI]; exists {
					return v1.ValidationError("OIDC provider configs %q and %q have duplicate IssuerURI: %s",
						previousConfig, config.ConfigurationName, config.IssuerURI)
				}
				uris[config.IssuerURI] = config.ConfigurationName
			}
		}

		return v1.ValidationSuccess()
	}
}

func oidcAuthModeValidator(authentication *Authentication) func(DbCommonSpec) v1.ValidationResult {
	return func(spec DbCommonSpec) v1.ValidationResult {
		// OIDC cannot be used for agent authentication so other auth mode has to enabled as well
		if len(authentication.Modes) == 1 {
			return v1.ValidationError("OIDC authentication cannot be used as the only authentication mechanism")
		}

		oidcProviderConfigs := authentication.OIDCProviderConfigs
		if len(oidcProviderConfigs) == 0 {
			return v1.ValidationError("At least one OIDC provider config needs to be specified when OIDC authentication is enabled")
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigsUniqueNameValidation(configs []OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(spec DbCommonSpec) v1.ValidationResult {
		configNames := make(map[string]bool)
		for _, config := range configs {
			if _, ok := configNames[config.ConfigurationName]; ok {
				return v1.ValidationError("OIDC provider config name %s is not unique", config.ConfigurationName)
			}

			configNames[config.ConfigurationName] = true
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigsSingleWorkforceIdentityFederationValidation(configs []OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(spec DbCommonSpec) v1.ValidationResult {
		workforceIdentityFederationConfigs := make([]string, 0)
		for _, config := range configs {
			if config.AuthorizationMethod == OIDCAuthorizationMethodWorkforceIdentityFederation {
				workforceIdentityFederationConfigs = append(workforceIdentityFederationConfigs, config.ConfigurationName)
			}
		}

		if len(workforceIdentityFederationConfigs) > 1 {
			configsSeparatedString := strings.Join(workforceIdentityFederationConfigs, ", ")
			return v1.ValidationError("Only one OIDC provider config can be configured with Workforce Identity Federation. "+
				"The following configs are configured with Workforce Identity Federation: %s", configsSeparatedString)
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigIssuerURIValidator(config OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(_ DbCommonSpec) v1.ValidationResult {
		url, err := util.ParseURL(config.IssuerURI)
		if err != nil {
			return v1.ValidationError("Invalid IssuerURI in OIDC provider config %q: %s", config.ConfigurationName, err.Error())
		}

		if url.Scheme != "https" {
			return v1.ValidationWarning("IssuerURI %s in OIDC provider config %q in not secure endpoint", url.String(), config.ConfigurationName)
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigClientIdValidator(config OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(_ DbCommonSpec) v1.ValidationResult {
		if config.AuthorizationMethod == OIDCAuthorizationMethodWorkforceIdentityFederation {
			if config.ClientId == nil || *config.ClientId == "" {
				return v1.ValidationError("ClientId has to be specified in OIDC provider config %q with Workforce Identity Federation", config.ConfigurationName)
			}
		} else if config.AuthorizationMethod == OIDCAuthorizationMethodWorkloadIdentityFederation {
			if config.ClientId != nil {
				return v1.ValidationWarning("ClientId will be ignored in OIDC provider config %q with Workload Identity Federation", config.ConfigurationName)
			}
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigRequestedScopesValidator(config OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(_ DbCommonSpec) v1.ValidationResult {
		if config.AuthorizationMethod == OIDCAuthorizationMethodWorkloadIdentityFederation {
			if len(config.RequestedScopes) > 0 {
				return v1.ValidationWarning("RequestedScopes will be ignored in OIDC provider config %q with Workload Identity Federation", config.ConfigurationName)
			}
		}

		return v1.ValidationSuccess()
	}
}

func oidcProviderConfigAuthorizationTypeValidator(config OIDCProviderConfig) func(DbCommonSpec) v1.ValidationResult {
	return func(_ DbCommonSpec) v1.ValidationResult {
		if config.AuthorizationType == OIDCAuthorizationTypeGroupMembership {
			if config.GroupsClaim == nil || *config.GroupsClaim == "" {
				return v1.ValidationError("GroupsClaim has to be specified in OIDC provider config %q when using Group Membership authorization", config.ConfigurationName)
			}
		} else if config.AuthorizationType == OIDCAuthorizationTypeUserID {
			if config.GroupsClaim != nil {
				return v1.ValidationWarning("GroupsClaim will be ignored in OIDC provider config %q when using User ID authorization", config.ConfigurationName)
			}
		}

		return v1.ValidationSuccess()
	}
}

func oidcAuthRequiresEnterprise(d DbCommonSpec) v1.ValidationResult {
	if d.Security.Authentication.IsOIDCEnabled() && !strings.HasSuffix(d.Version, "-ent") {
		return v1.ValidationError("Cannot enable OIDC authentication with MongoDB Community Builds")
	}
	return v1.ValidationSuccess()
}

func ldapAuthRequiresEnterprise(d DbCommonSpec) v1.ValidationResult {
	if d.Security.Authentication.IsLDAPEnabled() && !strings.HasSuffix(d.Version, "-ent") {
		return v1.ValidationError("Cannot enable LDAP authentication with MongoDB Community Builds")
	}
	return v1.ValidationSuccess()
}

func additionalMongodConfig(ms MongoDbSpec) v1.ValidationResult {
	if ms.ResourceType == ShardedCluster {
		if ms.AdditionalMongodConfig != nil && ms.AdditionalMongodConfig.object != nil && len(ms.AdditionalMongodConfig.object) > 0 {
			return v1.ValidationError("'spec.additionalMongodConfig' cannot be specified if type of MongoDB is %s", ShardedCluster)
		}
		return v1.ValidationSuccess()
	}
	// Standalone or ReplicaSet
	if ms.ShardSpec != nil || ms.ConfigSrvSpec != nil || ms.MongosSpec != nil {
		return v1.ValidationError("'spec.mongos', 'spec.configSrv', 'spec.shard' cannot be specified if type of MongoDB is %s", ms.ResourceType)
	}
	return v1.ValidationSuccess()
}

func replicasetMemberIsSpecified(ms MongoDbSpec) v1.ValidationResult {
	if ms.ResourceType == ReplicaSet && ms.Members == 0 {
		// VM-to-K8s migration: the replica set can exist with only externalMembers until in-cluster members are added.
		if len(ms.GetExternalMembers()) > 0 {
			return v1.ValidationSuccess()
		}
		return v1.ValidationError("'spec.members' must be specified if type of MongoDB is %s", ms.ResourceType)
	}
	return v1.ValidationSuccess()
}

// importToolVersionMatchesOperator rejects a resource generated by the migrate-to-mck import tool
// when the tool's version does not match the operator's, since the generated spec is version-coupled.
func importToolVersionMatchesOperator(m *MongoDB) v1.ValidationResult {
	if version, ok := m.Annotations[util.MigrateToolVersionAnnotation]; ok {
		if version != "latest" && version != util.OperatorVersion {
			return v1.ValidationError("The resource was generated with import tool version %s. Operator is on version %s. Make sure the version of the import tool matches the operator.", version, util.OperatorVersion)
		}
	}
	return v1.ValidationSuccess()
}

func agentModeIsSetIfMoreThanADeploymentAuthModeIsSet(d DbCommonSpec) v1.ValidationResult {
	if d.Security == nil || d.Security.Authentication == nil {
		return v1.ValidationSuccess()
	}
	if len(d.Security.Authentication.Modes) > 1 && d.Security.Authentication.Agents.Mode == "" {
		return v1.ValidationError("spec.security.authentication.agents.mode must be specified if more than one entry is present in spec.security.authentication.modes")
	}
	return v1.ValidationSuccess()
}

func ldapConfigIsSetIfLdapAuthModeIsEnabled(d DbCommonSpec) v1.ValidationResult {
	if d.Security == nil || !d.Security.Authentication.IsLDAPEnabled() {
		return v1.ValidationSuccess()
	}
	if d.Security.Authentication.Ldap == nil {
		return v1.ValidationError("spec.security.authentication.ldap must be specified if LDAP is present in spec.security.authentication.modes")
	}
	return v1.ValidationSuccess()
}

func ldapGroupDnIsSetIfLdapAuthzIsEnabledAndAgentsAreExternal(d DbCommonSpec) v1.ValidationResult {
	if d.Security == nil || d.Security.Authentication == nil || d.Security.Authentication.Ldap == nil {
		return v1.ValidationSuccess()
	}
	auth := d.Security.Authentication
	if auth.Ldap.AuthzQueryTemplate != "" && auth.Agents.AutomationLdapGroupDN == "" && stringutil.Contains([]string{"X509", "LDAP"}, auth.Agents.Mode) {
		return v1.ValidationError("automationLdapGroupDN must be specified if LDAP authorization is used and agent auth mode is $external (x509 or LDAP)")
	}
	return v1.ValidationSuccess()
}

func downloadBaseImmutable(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	if newObj.GetDownloadBase() != oldObj.GetDownloadBase() {
		return v1.ValidationError("'spec.downloadBase' cannot be changed once created")
	}
	return v1.ValidationSuccess()
}

func resourceTypeImmutable(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	if newObj.ResourceType != oldObj.ResourceType {
		return v1.ValidationError("'resourceType' cannot be changed once created")
	}
	return v1.ValidationSuccess()
}

// This validation blocks topology migrations for any MongoDB resource (Standalone, ReplicaSet, ShardedCluster)
func noTopologyMigration(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	if oldObj.GetTopology() != newObj.GetTopology() {
		return v1.ValidationError("Automatic Topology Migration (Single/Multi Cluster) is not supported for MongoDB resource")
	}
	return v1.ValidationSuccess()
}

// DenyManagedCertificateX509InternalClusterTransition keeps internalCluster fixed
// while operator-managed certificates are enabled: changing it goes through a
// mixed state where old and restarted members validate each other against different CAs.
//
// Deliberately a webhook validator and not a CRD CEL rule: this restriction is expected
// to be lifted once the transition is supported (KUBE-714), and a CEL rule would then require
// users to re-apply the CRDs to get past it. Keep it here, where it is removed with the operator.
func DenyManagedCertificateX509InternalClusterTransition(newObj, oldObj DbCommonSpec) v1.ValidationResult {
	newSecurity := newObj.GetSecurity()
	if !newSecurity.IsManagedCertificateEnabled() {
		return v1.ValidationSuccess()
	}
	if newSecurity.GetInternalClusterAuthenticationMode() != oldObj.GetSecurity().GetInternalClusterAuthenticationMode() {
		return v1.ValidationError("Cannot change spec.security.authentication.internalCluster when spec.security.managedCertificate is enabled")
	}
	return v1.ValidationSuccess()
}

// denyManagedCertificateX509InternalClusterTransition adapts the shared DbCommonSpec validator
// (which MongoDBMultiCluster calls directly) to the MongoDbSpec update-validator signature.
func denyManagedCertificateX509InternalClusterTransition(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	return DenyManagedCertificateX509InternalClusterTransition(newObj.DbCommonSpec, oldObj.DbCommonSpec)
}

func noSimultaneousTLSDisablingAndScaling(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	if newObj.ResourceType != ReplicaSet {
		return v1.ValidationSuccess()
	}

	// Check if TLS is being disabled (was enabled, now disabled)
	tlsWasEnabled := oldObj.IsSecurityTLSConfigEnabled()
	tlsWillBeDisabled := !newObj.IsSecurityTLSConfigEnabled()

	// Check if members count is changing
	membersChanging := oldObj.Members != newObj.Members

	if tlsWasEnabled && tlsWillBeDisabled && membersChanging {
		return v1.ValidationError("Cannot disable TLS and change member count simultaneously. Please apply these changes separately.")
	}

	return v1.ValidationSuccess()
}

func noExternalMembersAdditionOrChanges(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	externalMembers := newObj.GetExternalMembers()
	prevExternalMembers := oldObj.GetExternalMembers()
	prevExternalMembersMap := make(map[string]ExternalMember)

	for _, member := range prevExternalMembers {
		prevExternalMembersMap[member.ProcessName] = member
	}

	for _, member := range externalMembers {
		if prevMember, ok := prevExternalMembersMap[member.ProcessName]; ok {
			// If member is found in the previous external members, check if it's being modified
			if member != prevMember {
				return v1.ValidationError("Cannot make changes to existing external members. External member with process name %s was changed.", member.ProcessName)
			}
		} else {
			// If member is not found in the previous external members, it means it's being added
			return v1.ValidationError("Cannot add external members to an existing MongoDB resource. Please remove member with process name %s", member.ProcessName)
		}
	}
	return v1.ValidationSuccess()
}

// noShardNameOverridesAddedOrModified rejects updates that add or change shardNameOverrides entries.
// Entries are immutable once set because they map a shard to its AC identity.
func noShardNameOverridesAddedOrModified(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	oldByShardName := make(map[string]ShardNameOverride, len(oldObj.ShardNameOverrides))
	for _, o := range oldObj.ShardNameOverrides {
		oldByShardName[o.ShardName] = o
	}
	for _, n := range newObj.ShardNameOverrides {
		old, exists := oldByShardName[n.ShardName]
		if !exists {
			return v1.ValidationError("Cannot add shardNameOverrides entries to an existing MongoDB resource.")
		}
		if n != old {
			return v1.ValidationError("Cannot make changes to existing shardNameOverrides entries. Entry for shard %q was changed.", n.ShardName)
		}
	}
	return v1.ValidationSuccess()
}

// noShardNameOverridesRemovedForActiveShards ensures that only entries for scaled-away shards may be removed.
// It requires the full MongoDB object to resolve K8s shard names by index.
func (m *MongoDB) noShardNameOverridesRemovedForActiveShards(old *MongoDB) v1.ValidationResult {
	if len(m.Spec.ShardNameOverrides) >= len(old.Spec.ShardNameOverrides) {
		return v1.ValidationSuccess()
	}
	newByShardName := make(map[string]struct{}, len(m.Spec.ShardNameOverrides))
	for _, o := range m.Spec.ShardNameOverrides {
		newByShardName[o.ShardName] = struct{}{}
	}
	activeShardNames := make(map[string]struct{}, m.Spec.ShardCount)
	for i := 0; i < m.Spec.ShardCount; i++ {
		activeShardNames[m.ShardName(i)] = struct{}{}
	}
	for _, o := range old.Spec.ShardNameOverrides {
		if _, exists := newByShardName[o.ShardName]; exists {
			continue
		}
		// Entry was removed. It is only allowed if the shard no longer exists.
		if _, active := activeShardNames[o.ShardName]; active {
			return v1.ValidationError("Cannot remove shardNameOverrides entry for active shard %q.", o.ShardName)
		}
	}
	return v1.ValidationSuccess()
}

// nameOverrideImmutable rejects adding, changing, or removing an AC name override field.
// Overrides may only be set at creation.
func nameOverrideImmutable(fieldName, oldVal, newVal string) v1.ValidationResult {
	if newVal == oldVal {
		return v1.ValidationSuccess()
	}
	if oldVal == "" {
		return v1.ValidationError("Cannot add %s to an existing MongoDB resource.", fieldName)
	}
	return v1.ValidationError("Cannot change %s once set.", fieldName)
}

func noConfigServerNameOverrideChanges(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	return nameOverrideImmutable("configServerNameOverride", oldObj.ConfigServerNameOverride, newObj.ConfigServerNameOverride)
}

func noShardedClusterNameOverrideChanges(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	return nameOverrideImmutable("shardedClusterNameOverride", oldObj.ShardedClusterNameOverride, newObj.ShardedClusterNameOverride)
}

func noReplicaSetNameOverrideChanges(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	return nameOverrideImmutable("replicaSetNameOverride", oldObj.ReplicaSetNameOverride, newObj.ReplicaSetNameOverride)
}

// externalDomainLocation identifies one place where an external domain resolves: a tier of a
// sharded cluster (empty for replica sets and standalones) inside one member cluster (empty in
// single cluster topology).
type externalDomainLocation struct {
	tier    ShardedClusterTier
	cluster string
}

// describe renders the location as a suffix for an error message, empty for the single, top level
// location of a single cluster replica set.
func (l externalDomainLocation) describe() string {
	switch {
	case l.tier != "" && l.cluster != "":
		return fmt.Sprintf(" for %s in member cluster %q", l.tier, l.cluster)
	case l.tier != "":
		return fmt.Sprintf(" for %s", l.tier)
	case l.cluster != "":
		return fmt.Sprintf(" for member cluster %q", l.cluster)
	default:
		return ""
	}
}

// externalDomainClusterNames lists the member clusters a sharded cluster tier resolves its external
// access configuration in. A single cluster deployment has exactly one, unnamed, location.
func externalDomainClusterNames(spec MongoDbSpec, component *ShardedClusterComponentSpec) []string {
	if !spec.IsMultiCluster() || component == nil || len(component.ClusterSpecList) == 0 {
		return []string{""}
	}

	names := make([]string, 0, len(component.ClusterSpecList))
	for _, item := range component.ClusterSpecList {
		names = append(names, item.ClusterName)
	}

	return names
}

// externalDomainsByLocation resolves the external domain in force at every location of a spec. It
// deliberately compares effective domains rather than raw fields, so that moving the same value
// between spec.externalAccess and spec.<tier>.externalAccess, which the operator resolves
// identically, is not reported as a change.
func externalDomainsByLocation(spec MongoDbSpec) map[externalDomainLocation]*string {
	domains := map[externalDomainLocation]*string{}

	if spec.ResourceType != ShardedCluster {
		// Replica sets and standalones only ever read the top level field, see MongoDbSpec.GetExternalDomain.
		domains[externalDomainLocation{}] = spec.GetExternalDomain()
		return domains
	}

	tiers := []struct {
		component *ShardedClusterComponentSpec
		tier      ShardedClusterTier
	}{
		{spec.MongosSpec, TierMongos},
		{spec.ConfigSrvSpec, TierConfigSrv},
		{spec.ShardSpec, TierShard},
	}
	for _, t := range tiers {
		for _, cluster := range externalDomainClusterNames(spec, t.component) {
			loc := externalDomainLocation{tier: t.tier, cluster: cluster}
			domains[loc] = spec.EffectiveExternalDomain(t.component, t.tier, cluster)
		}
	}
	return domains
}

// noExternalDomainChanges rejects adding, changing or removing an external domain on an already
// deployed resource. This operation modifies all hostnames in the automation config.
// This is seen by OM as adding / modifying multiple processes at once and is rejected.
//
// Locations absent from the old spec are skipped: a member cluster being added to a multi cluster
// deployment has no existing pods and must be able to bring its own external domain. The converse
// is an accepted escape: renaming a member cluster, or dropping a component's clusterSpecList so its
// locations collapse onto the unnamed one, changes the keys and lets a simultaneous domain change
// through. Both already reshape the deployment far beyond its external domains.
func noExternalDomainChanges(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	oldDomains := externalDomainsByLocation(oldObj)
	newDomains := externalDomainsByLocation(newObj)

	locations := make([]externalDomainLocation, 0, len(newDomains))
	for loc := range newDomains {
		locations = append(locations, loc)
	}
	sort.Slice(locations, func(i, j int) bool {
		if locations[i].tier != locations[j].tier {
			return locations[i].tier < locations[j].tier
		}
		return locations[i].cluster < locations[j].cluster
	})

	for _, loc := range locations {
		oldDomain, existed := oldDomains[loc]
		if !existed {
			continue
		}
		newDomain := newDomains[loc]

		switch {
		case oldDomain == nil && newDomain == nil:
		case oldDomain == nil:
			return v1.ValidationError("Cannot add externalDomain%s to an existing MongoDB resource.", loc.describe())
		case newDomain == nil && *oldDomain == "":
			// The CRD rejects "", but CRD validation ratcheting lets older resources keep it, so they must always be able to drop it.
		case newDomain == nil:
			return v1.ValidationError("Cannot remove externalDomain%s from an existing MongoDB resource.", loc.describe())
		case *oldDomain != *newDomain:
			return v1.ValidationError("Cannot change externalDomain%s once set (%q -> %q).", loc.describe(), *oldDomain, *newDomain)
		}
	}

	return v1.ValidationSuccess()
}

// specWithExactlyOneSchema checks that exactly one among "Project/OpsManagerConfig/CloudManagerConfig"
// is configured, doing the "oneOf" validation in the webhook.
func specWithExactlyOneSchema(d DbCommonSpec) v1.ValidationResult {
	count := 0
	if *d.OpsManagerConfig != (PrivateCloudConfig{}) {
		count += 1
	}
	if *d.CloudManagerConfig != (PrivateCloudConfig{}) {
		count += 1
	}

	if count != 1 {
		return v1.ValidationError("either spec.cloudManager or spec.opsManager can be set")
	}
	return v1.ValidationSuccess()
}

func validateAgentAutoPEMKeyFilePath(d DbCommonSpec) v1.ValidationResult {
	auth := d.Security.Authentication
	if auth == nil {
		return v1.ValidationSuccess()
	}
	p := strings.TrimSpace(auth.Agents.AutoPEMKeyFilePath)
	if p == "" {
		return v1.ValidationSuccess()
	}
	if !d.GetSecurity().ShouldUseClientCertificates() {
		return v1.ValidationError("security.authentication.agents.autoPEMKeyFilePath requires clientCertificateSecretRef to be set")
	}
	if !util.IsPOSIXAbsolutePath(p) {
		return v1.ValidationError("security.authentication.agents.autoPEMKeyFilePath must be an absolute path without '..'")
	}
	return v1.ValidationSuccess()
}

func CommonValidators(db DbCommonSpec) []func(d DbCommonSpec) v1.ValidationResult {
	validators := []func(d DbCommonSpec) v1.ValidationResult{
		replicaSetHorizonsRequireTLS,
		deploymentsMustHaveTLSInX509Env,
		deploymentsMustHaveAtLeastOneAuthModeIfAuthIsEnabled,
		deploymentsMustHaveAgentModeInAuthModes,
		validateAgentAutoPEMKeyFilePath,
		scramSha1AuthValidation,
		ldapAuthRequiresEnterprise,
		rolesAttributeIsCorrectlyConfigured,
		agentModeIsSetIfMoreThanADeploymentAuthModeIsSet,
		ldapConfigIsSetIfLdapAuthModeIsEnabled,
		ldapGroupDnIsSetIfLdapAuthzIsEnabledAndAgentsAreExternal,
		specWithExactlyOneSchema,
		featureCompatibilityVersionValidation,
	}

	validators = append(validators, oidcAuthValidators(db)...)

	return validators
}

func featureCompatibilityVersionValidation(d DbCommonSpec) v1.ValidationResult {
	fcv := d.FeatureCompatibilityVersion
	return ValidateFCV(fcv)
}

func ValidateFCV(fcvStringPointer *string) v1.ValidationResult {
	if fcvStringPointer != nil {
		fcvString := *fcvStringPointer
		if fcvString == util.AlwaysMatchVersionFCV {
			return v1.ValidationSuccess()
		}

		splitted := strings.Split(fcvString, ".")
		if len(splitted) != 2 {
			return v1.ValidationError("invalid feature compatibility version %q, possible values are: '%s' or 'major.minor'", fcvString, util.AlwaysMatchVersionFCV)
		}

		_, err := fcv.FeatureCompatibilityVersionToSemverFormat(fcvString)
		if err != nil {
			return v1.ValidationError("invalid feature compatibility version %q: %s", fcvString, err)
		}
	}
	return v1.ValidationResult{}
}

// countMemberConfigChangesForExistingMembers returns how many of the first
// existingMembersCount MemberConfig entries have a different effective votes
// or priority between newConf and oldConf.
// Indices beyond existingMembersCount are intentionally ignored so that a new
// entry appended for a freshly added k8s member is not counted as a change.
func countMemberConfigChangesForExistingMembers(newConf, oldConf []automationconfig.MemberOptions, existingMembersCount int) int {
	changes := 0
	for i := range existingMembersCount {
		var oldOpts, newOpts automationconfig.MemberOptions
		if i < len(oldConf) {
			oldOpts = oldConf[i]
		}
		if i < len(newConf) {
			newOpts = newConf[i]
		}
		if oldOpts.GetVotes() != newOpts.GetVotes() || oldOpts.GetPriority() != newOpts.GetPriority() {
			changes++
		}
	}
	return changes
}

// atMostOneMigrationChangeAtATime enforces that during migration (when
// externalMembers is present on the old object) only one type of change may
// occur per update: adding Kubernetes members, removing external members, or
// updating member votes/priority — never two types simultaneously. Kubernetes
// members may not be removed while migration is in progress.
func atMostOneMigrationChangeAtATime(newObj, oldObj MongoDbSpec) v1.ValidationResult {
	if len(oldObj.ExternalMembers) == 0 {
		return v1.ValidationSuccess()
	}

	// The member delta and the memberConfig bound are computed per resource type.
	var membersDelta, existingMembersCount int
	switch newObj.ResourceType {
	case ShardedCluster:
		perShardDelta := newObj.MongodsPerShardCount - oldObj.MongodsPerShardCount
		shardCountDelta := newObj.ShardCount - oldObj.ShardCount
		configSrvDelta := newObj.ConfigServerCount - oldObj.ConfigServerCount
		mongosDelta := newObj.MongosCount - oldObj.MongosCount
		// The four counts fold into one delta, they all represent the same migration step.
		if perShardDelta < 0 || shardCountDelta < 0 || configSrvDelta < 0 || mongosDelta < 0 {
			membersDelta = -1
		} else if perShardDelta > 0 || shardCountDelta > 0 || configSrvDelta > 0 || mongosDelta > 0 {
			membersDelta = 1
		}
		// spec.memberConfig applies to both config server and shard members.
		existingMembersCount = max(oldObj.ConfigServerCount, oldObj.MongodsPerShardCount)
	default:
		membersDelta = newObj.Members - oldObj.Members
		existingMembersCount = oldObj.Members
	}

	externalDelta := len(oldObj.ExternalMembers) - len(newObj.ExternalMembers)
	memberConfigChanges := countMemberConfigChangesForExistingMembers(
		newObj.MemberConfig, oldObj.MemberConfig, existingMembersCount,
	)

	if membersDelta < 0 {
		return v1.ValidationError("Kubernetes members may not be removed during migration")
	}
	if externalDelta < 0 {
		return v1.ValidationError("external members may not be added once migration has started")
	}

	activeChanges := 0
	if membersDelta > 0 {
		activeChanges++
	}
	if externalDelta > 0 {
		activeChanges++
	}
	if memberConfigChanges > 0 {
		activeChanges++
	}
	if activeChanges > 1 {
		return v1.ValidationError("only one migration change type is allowed per update: adding Kubernetes members, removing external members, or updating member votes/priority")
	}

	return v1.ValidationSuccess()
}

func (m *MongoDB) RunValidations(old *MongoDB) []v1.ValidationResult {
	// The below validators apply to all MongoDB resource (but not MongoDBMulti), regardless of the value of the
	// Topology field
	metaValidators := []func(m *MongoDB) v1.ValidationResult{
		importToolVersionMatchesOperator,
	}

	mongoDBValidators := []func(m MongoDbSpec) v1.ValidationResult{
		horizonsMustEqualMembers,
		horizonDomainNamesMustBeValid,
		additionalMongodConfig,
		replicasetMemberIsSpecified,
	}

	updateValidators := []func(newObj MongoDbSpec, oldObj MongoDbSpec) v1.ValidationResult{
		resourceTypeImmutable,
		downloadBaseImmutable,
		noTopologyMigration,
		denyManagedCertificateX509InternalClusterTransition,
		noSimultaneousTLSDisablingAndScaling,
		atMostOneMigrationChangeAtATime,
		noExternalMembersAdditionOrChanges,
		noShardNameOverridesAddedOrModified,
		noConfigServerNameOverrideChanges,
		noShardedClusterNameOverrideChanges,
		noReplicaSetNameOverrideChanges,
		noExternalDomainChanges,
	}

	var validationResults []v1.ValidationResult

	for _, validator := range metaValidators {
		res := validator(m)
		if res.Level > 0 {
			validationResults = append(validationResults, res)
		}
	}

	for _, validator := range mongoDBValidators {
		res := validator(m.Spec)
		if res.Level > 0 {
			validationResults = append(validationResults, res)
		}
	}

	for _, validator := range CommonValidators(m.Spec.DbCommonSpec) {
		res := validator(m.Spec.DbCommonSpec)
		if res.Level > 0 {
			validationResults = append(validationResults, res)
		}
	}

	if m.GetResourceType() == ShardedCluster {
		for _, validator := range ShardedClusterCommonValidators() {
			res := validator(*m)
			if res.Level > 0 {
				validationResults = append(validationResults, res)
			}
		}

		if m.Spec.IsMultiCluster() {
			for _, validator := range ShardedClusterMultiValidators() {
				results := validator(*m)
				for _, res := range results {
					if res.Level > 0 {
						validationResults = append(validationResults, res)
					}
				}
			}
		} else {
			for _, validator := range ShardedClusterSingleValidators() {
				res := validator(*m)
				if res.Level > 0 {
					validationResults = append(validationResults, res)
				}
			}
		}
	}

	if old == nil {
		return validationResults
	}
	for _, validator := range updateValidators {
		res := validator(m.Spec, old.Spec)
		if res.Level > 0 {
			validationResults = append(validationResults, res)
		}
	}
	if res := m.noShardNameOverridesRemovedForActiveShards(old); res.Level > 0 {
		validationResults = append(validationResults, res)
	}

	return validationResults
}

func (m *MongoDB) ProcessValidationsOnReconcile(old *MongoDB) error {
	for _, res := range m.RunValidations(old) {
		if res.Level == v1.ErrorLevel {
			return errors.New(res.Msg)
		}

		if res.Level == v1.WarningLevel {
			m.AddWarningIfNotExists(status.Warning(res.Msg))
		}
	}

	return nil
}

func ValidateUniqueClusterNames(ms ClusterSpecList) v1.ValidationResult {
	present := make(map[string]struct{})

	for _, e := range ms {
		if _, ok := present[e.ClusterName]; ok {
			return v1.ValidationError("Multiple clusters with the same name (%s) are not allowed", e.ClusterName)
		}
		present[e.ClusterName] = struct{}{}
	}
	return v1.ValidationSuccess()
}

func ValidateNonEmptyClusterSpecList(ms ClusterSpecList) v1.ValidationResult {
	if len(ms) == 0 {
		return v1.ValidationError("ClusterSpecList empty is not allowed, please define at least one cluster")
	}
	return v1.ValidationSuccess()
}

func ValidateMemberClusterIsSubsetOfKubeConfig(ms ClusterSpecList) v1.ValidationResult {
	// read the mounted kubeconfig file and
	kubeConfigFile, err := multicluster.NewKubeConfigFile(multicluster.GetKubeConfigPath())
	if err != nil {
		// log the error here?
		return v1.ValidationSuccess()
	}

	kubeConfig, err := kubeConfigFile.LoadKubeConfigFile()
	if err != nil {
		// log the error here?
		return v1.ValidationSuccess()
	}

	clusterNames := kubeConfig.GetMemberClusterNames()
	notPresentClusters := make([]string, 0)

	for _, e := range ms {
		if !slices.Contains(clusterNames, e.ClusterName) {
			notPresentClusters = append(notPresentClusters, e.ClusterName)
		}
	}
	if len(notPresentClusters) > 0 {
		return v1.ValidationWarning("The following clusters specified in ClusterSpecList is not present in Kubeconfig: %s, instead - the following are: %+v", notPresentClusters, clusterNames)
	}
	return v1.ValidationSuccess()
}
