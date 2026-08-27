package telemetry

import (
	"context"
	"runtime"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeclient "sigs.k8s.io/controller-runtime/pkg/client"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	mcov1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/versionutil"
)

const (
	InstallerEnvVar = "MCK_INSTALLER"
)

// Logger should default to the global default from zap. Running into the main function of this package
// should reconfigure zap.
var Logger = zap.S()

func ConfigureLogger() {
	Logger = zap.S().With("module", "Telemetry")
}

type ConfigClient interface {
	GetConfig() *rest.Config
	GetAPIReader() kubeclient.Reader
}

type LeaderRunnable struct {
	memberClustersProvider *multicluster.Provider
	operatorMgr            manager.Manager
	atlasClient            *Client
	currentNamespace       string
	mongodbImage           string
	databaseNonStaticImage string
	installerMethod        string
	configuredOperatorEnv  util.OperatorEnvironment
	defaultArchitecture    architectures.DefaultArchitecture
	config                 Config
}

func (l *LeaderRunnable) NeedLeaderElection() bool {
	return true
}

func NewLeaderRunnable(operatorMgr manager.Manager, memberClustersProvider *multicluster.Provider, currentNamespace, mongodbImage, databaseNonStaticImage, installerMethod string, operatorEnv util.OperatorEnvironment, defaultArchitecture architectures.DefaultArchitecture, config Config) (*LeaderRunnable, error) {
	atlasClient, err := NewClient(nil)
	if err != nil {
		return nil, xerrors.Errorf("Failed creating atlas telemetry client: %w", err)
	}
	return &LeaderRunnable{
		atlasClient:            atlasClient,
		operatorMgr:            operatorMgr,
		memberClustersProvider: memberClustersProvider,
		currentNamespace:       currentNamespace,
		configuredOperatorEnv:  operatorEnv,
		mongodbImage:           mongodbImage,
		databaseNonStaticImage: databaseNonStaticImage,
		installerMethod:        installerMethod,
		defaultArchitecture:    defaultArchitecture,
		config:                 config,
	}, nil
}

func (l *LeaderRunnable) Start(ctx context.Context) error {
	Logger.Debug("Starting leader-only telemetry goroutine")
	RunTelemetry(ctx, l.mongodbImage, l.databaseNonStaticImage, l.currentNamespace, l.installerMethod, l.operatorMgr, l.memberClustersProvider, l.atlasClient, l.configuredOperatorEnv, l.defaultArchitecture, l.config)

	return nil
}

type snapshotCollector func(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, mongodbImage, databaseNonStaticImage string) []Event

// RunTelemetry lists the specified CRDs and sends them as events to Segment
func RunTelemetry(leaderTrace context.Context, mongodbImage, databaseNonStaticImage, namespace, installerMethod string, operatorClusterMgr manager.Manager, memberClustersProvider *multicluster.Provider, atlasClient *Client, configuredOperatorEnv util.OperatorEnvironment, defaultArchitecture architectures.DefaultArchitecture, cfg Config) {
	Logger.Debug("Collecting telemetry!")
	ctx, span := TRACER.Start(leaderTrace, "RunTelemetry")
	span.SetAttributes(
		attribute.String("mck.resource.type", "telemetry-collection"),
	)
	defer span.End()

	// The collection frequency comes pre-validated and defaulted from the OperatorConfig CR.
	// Guard against a non-positive value as a defensive measure since time.NewTicker panics on <= 0.
	duration := cfg.CollectionFrequency
	if duration <= 0 {
		Logger.Warnf("Telemetry collection frequency is not positive (%s), using default %s", duration, DefaultCollectionFrequency)
		duration = DefaultCollectionFrequency
	}
	Logger.Debugf("Telemetry collection frequency is set to: %s", duration)

	// converting to a smaller interface for better testing and clearer responsibilities
	memberClusterConfigClients := func() map[string]ConfigClient {
		cc := map[string]ConfigClient{}
		for s, e := range memberClustersProvider.Entries() {
			cc[s] = e.Cluster
		}
		return cc
	}

	// Mapping of snapshot types to their respective collector functions
	// The functions are not 100% identical, this map takes care of that
	snapshotCollectors := map[EventType]func(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, mongodbImage, databaseNonStaticImage string) []Event{
		Operators: func(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, _, _ string) []Event {
			return collectOperatorSnapshot(ctx, memberClusterMap, operatorClusterMgr, operatorUUID, installerMethod, cfg.KubeTimeout)
		},
		Clusters: func(ctx context.Context, cc map[string]ConfigClient, operatorClusterMgr manager.Manager, _, _, _ string) []Event {
			return collectClustersSnapshot(ctx, cc, operatorClusterMgr, cfg.KubeTimeout)
		},
		Deployments: func(ctx context.Context, _ map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, mongodbImage, databaseNonStaticImage string) []Event {
			return collectDeploymentsSnapshot(ctx, operatorClusterMgr, operatorUUID, mongodbImage, databaseNonStaticImage, defaultArchitecture)
		},
	}

	collectFunc := func() {
		Logger.Debug("Collecting data")

		// we are calling this per "ticker" as customers might enable RBACs after the operator has been deployed
		operatorUUID := getOrGenerateOperatorUUID(ctx, operatorClusterMgr.GetClient(), namespace)

		cc := memberClusterConfigClients()
		for eventType, f := range snapshotCollectors {
			collectAndSendSnapshot(ctx, eventType, f, cc, operatorClusterMgr, operatorUUID, mongodbImage, databaseNonStaticImage, namespace, atlasClient, configuredOperatorEnv, cfg)
		}
	}

	collectFunc()

	ticker := time.NewTicker(duration)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			Logger.Debug("Received Shutdown; shutting down")
			return
		case <-ticker.C:
			collectFunc()
		}
	}
}

func collectAndSendSnapshot(ctx context.Context, eventType EventType, cf snapshotCollector, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, mongodbImage, databaseNonStaticImage, namespace string, atlasClient *Client, configuredOperatorEnv util.OperatorEnvironment, cfg Config) {
	if !cfg.collectionEnabled(eventType) {
		return
	}

	Logger.Debugf("Collecting %s events!", eventType)

	events := cf(ctx, memberClusterMap, operatorClusterMgr, operatorUUID, mongodbImage, databaseNonStaticImage)
	for _, event := range events {
		event.Properties["operatorEnvironment"] = configuredOperatorEnv.String()
	}

	handleEvents(ctx, atlasClient, events, eventType, namespace, operatorClusterMgr.GetClient(), cfg.SendEnabled, cfg.SendFrequency)
}

func collectOperatorSnapshot(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, operatorUUID, installerMethod string, kubeTimeout time.Duration) []Event {
	var kubeClusterUUIDList []string
	uncachedClient := operatorClusterMgr.GetAPIReader()
	kubeClusterOperatorUUID := getKubernetesClusterUUID(ctx, uncachedClient, kubeTimeout)

	// in single cluster we don't fill the memberClusterMap
	if len(memberClusterMap) == 0 {
		memberClusterMap["single"] = operatorClusterMgr
	}

	for _, c := range memberClusterMap {
		uncachedClient := c.GetAPIReader()
		uid := getKubernetesClusterUUID(ctx, uncachedClient, kubeTimeout)
		kubeClusterUUIDList = append(kubeClusterUUIDList, uid)
	}

	slices.Sort(kubeClusterUUIDList)

	operatorEvent := OperatorUsageSnapshotProperties{
		KubernetesClusterID:  kubeClusterOperatorUUID,
		KubernetesClusterIDs: kubeClusterUUIDList,
		OperatorID:           operatorUUID,
		OperatorVersion:      versionutil.StaticContainersOperatorVersion(),
		OperatorType:         MEKO,
		OperatorArchitecture: runtime.GOARCH,
		OperatorOS:           runtime.GOOS,
		OperatorInstaller:    installerMethod,
	}

	event := createEvent(operatorEvent, time.Now(), Operators)
	if event == nil {
		return []Event{}
	}

	return []Event{*event}
}

func collectDeploymentsSnapshot(ctx context.Context, operatorClusterMgr manager.Manager, operatorUUID, mongodbImage, databaseNonStaticImage string, defaultArchitecture architectures.DefaultArchitecture) []Event {
	var events []Event
	operatorClusterClient := operatorClusterMgr.GetClient()
	if operatorClusterClient == nil {
		Logger.Debug("No operatorClusterClient available, not collecting Deployments!")
		return nil
	}

	now := time.Now()
	events = append(events, getMdbEvents(ctx, operatorClusterClient, operatorUUID, mongodbImage, databaseNonStaticImage, defaultArchitecture, now)...)
	events = append(events, addMultiEvents(ctx, operatorClusterClient, operatorUUID, mongodbImage, databaseNonStaticImage, defaultArchitecture, now)...)
	// No need to pass databaseNonStaticImage because it is for sure not enterprise image
	events = append(events, addOmEvents(ctx, operatorClusterClient, operatorUUID, mongodbImage, defaultArchitecture, now)...)
	events = append(events, addCommunityEvents(ctx, operatorClusterClient, operatorUUID, now)...)
	events = append(events, addSearchEvents(ctx, operatorClusterClient, operatorUUID, defaultArchitecture, now)...)
	return events
}

func getMdbEvents(ctx context.Context, operatorClusterClient kubeclient.Client, operatorUUID, mongodbImage, databaseNonStaticImage string, defaultArchitecture architectures.DefaultArchitecture, now time.Time) []Event {
	var events []Event
	mdbList := &mdbv1.MongoDBList{}

	if err := operatorClusterClient.List(ctx, mdbList); err != nil {
		Logger.Warnf("failed to fetch MongoDBList from Kubernetes: %v", err)
	} else {
		for _, item := range mdbList.Items {
			imageURL := mongodbImage
			if !architectures.IsRunningStaticArchitecture(item.Annotations, defaultArchitecture) {
				imageURL = databaseNonStaticImage
			}

			numberOfClustersUsed := getMaxNumberOfClustersSCIsDeployedOn(item)
			properties := DeploymentUsageSnapshotProperties{
				Role:                     item.Spec.Role,
				DeploymentUID:            item.TelemetryIdentifier(),
				OperatorID:               operatorUUID,
				Architecture:             string(architectures.GetArchitecture(item.Annotations, defaultArchitecture)),
				IsMultiCluster:           item.Spec.IsMultiCluster(),
				Type:                     string(item.Spec.GetResourceType()),
				IsRunningEnterpriseImage: images.IsEnterpriseImage(imageURL),
				ExternalDomains:          getExternalDomainPropertyForMongoDB(item),
				CustomRoles:              getCustomRoles(item.Spec.Security),
				AuthenticationModes:      getAuthenticationModes(item.Spec.Security),
				AuthenticationAgentMode:  getAuthenticationAgentMode(item.Spec.Security),
			}

			if numberOfClustersUsed > 0 {
				properties.DatabaseClusters = &numberOfClustersUsed
			}

			populateManagedCertificateFields(&properties, item.Spec.Security)
			populateMigrationFields(&properties, item.Status.Conditions, len(item.Spec.GetExternalMembers()))

			if event := createEvent(properties, now, Deployments); event != nil {
				events = append(events, *event)
			}
		}
	}
	return events
}

func addMultiEvents(ctx context.Context, operatorClusterClient kubeclient.Client, operatorUUID, mongodbImage, databaseNonStaticImage string, defaultArchitecture architectures.DefaultArchitecture, now time.Time) []Event {
	var events []Event

	mdbMultiList := &mdbmultiv1.MongoDBMultiClusterList{}
	if err := operatorClusterClient.List(ctx, mdbMultiList); err != nil {
		Logger.Warnf("failed to fetch MongoDBMultiList from Kubernetes: %v", err)
	}
	for _, item := range mdbMultiList.Items {
		imageURL := mongodbImage
		if !architectures.IsRunningStaticArchitecture(item.Annotations, defaultArchitecture) {
			imageURL = databaseNonStaticImage
		}

		clusters := len(item.Spec.ClusterSpecList)

		properties := DeploymentUsageSnapshotProperties{
			DatabaseClusters:         &clusters, // cannot be null in mdbmulti
			Role:                     item.Spec.Role,
			DeploymentUID:            item.TelemetryIdentifier(),
			OperatorID:               operatorUUID,
			Architecture:             string(architectures.GetArchitecture(item.Annotations, defaultArchitecture)),
			IsMultiCluster:           true,
			Type:                     string(item.Spec.GetResourceType()),
			IsRunningEnterpriseImage: images.IsEnterpriseImage(imageURL),
			ExternalDomains:          getExternalDomainPropertyForMongoDBMulti(item),
			CustomRoles:              getCustomRoles(item.Spec.Security),
			AuthenticationModes:      getAuthenticationModes(item.Spec.Security),
			AuthenticationAgentMode:  getAuthenticationAgentMode(item.Spec.Security),
		}

		populateManagedCertificateFields(&properties, item.Spec.Security)

		if event := createEvent(properties, now, Deployments); event != nil {
			events = append(events, *event)
		}
	}

	return events
}

func addOmEvents(ctx context.Context, operatorClusterClient kubeclient.Client, operatorUUID, mongodbImage string, defaultArchitecture architectures.DefaultArchitecture, now time.Time) []Event {
	var events []Event
	omList := &omv1.MongoDBOpsManagerList{}

	if err := operatorClusterClient.List(ctx, omList); err != nil {
		Logger.Warnf("failed to fetch OMList from Kubernetes: %v", err)
	} else {
		for _, item := range omList.Items {
			// Detect enterprise
			omClusters := len(item.Spec.ClusterSpecList)
			appDBProperties := getAppDBProperties(ctx, operatorClusterClient, item)
			properties := DeploymentUsageSnapshotProperties{
				AppDBBackupMode:          appDBProperties.BackupMode,
				ExternalAppDB:            appDBProperties.ExternalAppDB,
				DeploymentUID:            string(item.UID),
				OperatorID:               operatorUUID,
				Architecture:             string(architectures.GetArchitecture(item.Annotations, defaultArchitecture)),
				IsMultiCluster:           item.Spec.IsMultiCluster(),
				Type:                     "OpsManager",
				IsRunningEnterpriseImage: images.IsEnterpriseImage(mongodbImage),
				ExternalDomains:          appDBProperties.ExternalDomains,
			}

			if omClusters > 0 {
				properties.OmClusters = &omClusters
			}

			if appDBProperties.Clusters > 0 {
				properties.AppDBClusters = &appDBProperties.Clusters
			}

			populateOmManagedCertificateFields(&properties, &item)

			if event := createEvent(properties, now, Deployments); event != nil {
				events = append(events, *event)
			}
		}
	}
	return events
}

type AppDBProperties struct {
	ExternalAppDB   string
	BackupMode      string
	Clusters        int
	ExternalDomains string
}

func getAppDBProperties(ctx context.Context, operatorClusterClient kubeclient.Client, om omv1.MongoDBOpsManager) AppDBProperties {
	ref := om.Spec.ExternalAppDBRef
	if ref != nil {
		return resolveExternalAppDBProperties(ctx, operatorClusterClient, ref)
	}

	return AppDBProperties{
		Clusters:        len(om.Spec.AppDB.ClusterSpecList),
		ExternalDomains: getExternalDomainPropertyForAppDB(om),
	}
}

func createEvent(properties FlatProperties, now time.Time, eventType EventType) *Event {
	convertedProperties, err := properties.ConvertToFlatMap()
	if err != nil {
		Logger.Debugf("failed to parse %s properties: %v", eventType, err)
		return nil
	}

	return &Event{
		Timestamp:  now,
		Source:     eventType,
		Properties: convertedProperties,
	}
}

func addCommunityEvents(ctx context.Context, operatorClusterClient kubeclient.Client, operatorUUID string, now time.Time) []Event {
	var events []Event
	communityList := &mcov1.MongoDBCommunityList{}

	if err := operatorClusterClient.List(ctx, communityList); err != nil {
		Logger.Warnf("failed to fetch MongoDBCommunityList from Kubernetes: %v", err)
	} else {
		for _, item := range communityList.Items {
			properties := DeploymentUsageSnapshotProperties{
				DeploymentUID:            string(item.UID),
				OperatorID:               operatorUUID,
				Architecture:             "static", // Community operator is always static
				IsMultiCluster:           false,    // Community operator doesn't support multi-cluster
				Type:                     "Community",
				IsRunningEnterpriseImage: isCommunityRunningEnterpriseImage(item),
			}
			if event := createEvent(properties, now, Deployments); event != nil {
				events = append(events, *event)
			}
		}
	}
	return events
}

// isCommunityRunningEnterpriseImage checks if a MongoDBCommunity CR is configured to run an
// enterprise MongoDB image. Community CRs default to the community server image; enterprise
// is only used when the user explicitly overrides the mongod container image in the CR spec.
func isCommunityRunningEnterpriseImage(mdb mcov1.MongoDBCommunity) bool {
	for _, c := range mdb.Spec.StatefulSetConfiguration.SpecWrapper.Spec.Template.Spec.Containers {
		if c.Name == "mongod" && len(c.Image) > 0 {
			return images.IsEnterpriseImage(c.Image)
		}
	}
	return false
}

func resolveSearchSource(ctx context.Context, operatorClusterClient kubeclient.Client, source *userv1.MongoDBResourceRef, defaultArchitecture architectures.DefaultArchitecture) (architecture string, isEnterprise bool, ok bool) {
	if source == nil {
		return "external", false, true // we cheat and hijack the Architecture field to indicate this Search resource is configured with an external MongoDB source
	}

	key := kubeclient.ObjectKey{Namespace: source.Namespace, Name: source.Name}

	mdb := &mdbv1.MongoDB{}
	if err := operatorClusterClient.Get(ctx, key, mdb); err == nil {
		return string(architectures.GetArchitecture(mdb.Annotations, defaultArchitecture)), true, true
	}

	mdbc := &mcov1.MongoDBCommunity{}
	if err := operatorClusterClient.Get(ctx, key, mdbc); err == nil {
		return "static", false, true // Community is always static
	}

	return "", false, false // likely the database resource doesn't exist yet, skip telemetry for this item for now
}

func addSearchEvents(ctx context.Context, operatorClusterClient kubeclient.Client, operatorUUID string, defaultArchitecture architectures.DefaultArchitecture, now time.Time) []Event {
	var events []Event
	searchList := &searchv1.MongoDBSearchList{}

	if err := operatorClusterClient.List(ctx, searchList); err != nil {
		Logger.Warnf("failed to fetch MongoDBSearchList from Kubernetes: %v", err)
		return nil
	}

	for _, item := range searchList.Items {
		architecture, isEnterprise, ok := resolveSearchSource(ctx, operatorClusterClient, item.GetMongoDBResourceRef(), defaultArchitecture)
		if !ok { // search source doesn't exist yet, don't generate a telemetry event
			continue
		}
		properties := SearchDeploymentUsageSnapshotProperties{
			DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
				DeploymentUID:            string(item.UID),
				OperatorID:               operatorUUID,
				Architecture:             architecture,
				IsMultiCluster:           false, // Search doesn't support multi-cluster
				Type:                     "Search",
				IsRunningEnterpriseImage: isEnterprise,
			},
			IsAutoEmbeddingEnabled: item.Spec.AutoEmbedding != nil,
		}
		if event := createEvent(properties, now, Deployments); event != nil {
			events = append(events, *event)
		}
	}
	return events
}

func getMaxNumberOfClustersSCIsDeployedOn(item mdbv1.MongoDB) int {
	var numberOfClustersUsed int
	if item.Spec.ConfigSrvSpec != nil {
		numberOfClustersUsed = len(item.Spec.ConfigSrvSpec.ClusterSpecList)
	}
	if item.Spec.MongosSpec != nil {
		numberOfClustersUsed = max(numberOfClustersUsed, len(item.Spec.MongosSpec.ClusterSpecList))
	}
	if item.Spec.ShardSpec != nil {
		numberOfClustersUsed = max(numberOfClustersUsed, len(item.Spec.ShardSpec.ClusterSpecList))
	}
	return numberOfClustersUsed
}

func handleEvents(ctx context.Context, atlasClient *Client, events []Event, eventType EventType, namespace string, operatorClusterClient kubeclient.Client, sendEnabled bool, sendFrequency time.Duration) {
	if err := updateTelemetryConfigMapPayload(ctx, operatorClusterClient, events, namespace, OperatorConfigMapTelemetryConfigMapName, eventType); err != nil {
		Logger.Debugf("Failed to save last collected events: %s. Not sending data", err)
		return
	}

	if !sendEnabled {
		Logger.Debugf("Telemetry deactivated, not sending it for eventType: %s", string(eventType))
		return
	}

	isOlder, err := isTimestampOlderThanConfiguredFrequency(ctx, operatorClusterClient, namespace, OperatorConfigMapTelemetryConfigMapName, eventType, sendFrequency)
	if err != nil {
		Logger.Debugf("Failed to check for timestamp in configmap; not sending data: %s", err)
		return
	}

	if !isOlder {
		Logger.Debugf("Not older than the configured collection interval, not sending telemetry!")
		return
	}

	if sendErr := atlasClient.SendEventWithRetry(ctx, events); sendErr == nil {
		if updateErr := updateTelemetryConfigMapTimeStamp(ctx, operatorClusterClient, namespace, OperatorConfigMapTelemetryConfigMapName, eventType); updateErr != nil {
			Logger.Debugf("Failed saving timestamp of successful sending of data for type: %s with error: %s", eventType, updateErr)
		}
	} else {
		Logger.Debugf("Encountered error while trying to send payload to atlas; err: %s", sendErr)
	}
}

func collectClustersSnapshot(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, kubeTimeout time.Duration) []Event {
	allClusterDetails := getClusterProperties(ctx, memberClusterMap, operatorClusterMgr, kubeTimeout)
	now := time.Now()

	var events []Event

	for _, properties := range allClusterDetails {
		if event := createEvent(properties, now, Clusters); event != nil {
			events = append(events, *event)
		}
	}

	return events
}

func getClusterProperties(ctx context.Context, memberClusterMap map[string]ConfigClient, operatorClusterMgr manager.Manager, kubeTimeout time.Duration) []KubernetesClusterUsageSnapshotProperties {
	operatorMemberClusterProperties := detectClusterInfos(ctx, map[string]ConfigClient{"operator": operatorClusterMgr}, kubeTimeout)
	memberClustersProperties := detectClusterInfos(ctx, memberClusterMap, kubeTimeout)

	uniqueProperties := make(map[string]KubernetesClusterUsageSnapshotProperties)
	for _, property := range append(operatorMemberClusterProperties, memberClustersProperties...) {
		uniqueProperties[property.KubernetesClusterID] = property
	}

	allClusterDetails := make([]KubernetesClusterUsageSnapshotProperties, 0, len(uniqueProperties))
	for _, properties := range uniqueProperties {
		allClusterDetails = append(allClusterDetails, properties)
	}

	return allClusterDetails
}

const (
	ExternalDomainMixed           = "Mixed"
	ExternalDomainClusterSpecific = "ClusterSpecific"
	ExternalDomainUniform         = "Uniform"
	ExternalDomainNone            = "None"
)

func getExternalDomainPropertyForMongoDB(mdb mdbv1.MongoDB) string {
	isClusterSpecificExternalDomainSpecified := isExternalDomainSpecifiedInAnyShardedClusterSpec(mdb)

	return getExternalDomainGeneric(mdb.Spec.GetExternalDomain(), isClusterSpecificExternalDomainSpecified)
}

func getExternalDomainPropertyForMongoDBMulti(mdb mdbmultiv1.MongoDBMultiCluster) string {
	isClusterSpecificExternalDomainSpecified := isExternalDomainSpecifiedInClusterSpecList(mdb.Spec.ClusterSpecList)

	return getExternalDomainGeneric(mdb.Spec.GetExternalDomain(), isClusterSpecificExternalDomainSpecified)
}

func getExternalDomainPropertyForAppDB(om omv1.MongoDBOpsManager) string {
	isClusterSpecificExternalDomainSpecified := isExternalDomainSpecifiedInClusterSpecList(om.Spec.AppDB.ClusterSpecList)

	return getExternalDomainGeneric(om.Spec.AppDB.GetExternalDomain(), isClusterSpecificExternalDomainSpecified)
}

func getExternalDomainGeneric(externalDomain *string, isClusterSpecificExternalDomainSpecified bool) string {
	return mapExternalDomainConfigurationToEnum(externalDomain != nil, isClusterSpecificExternalDomainSpecified)
}

func mapExternalDomainConfigurationToEnum(isUniformExternalDomainSpecified bool, isClusterSpecificExternalDomainSpecified bool) string {
	if isUniformExternalDomainSpecified && isClusterSpecificExternalDomainSpecified {
		return ExternalDomainMixed
	}

	if isClusterSpecificExternalDomainSpecified {
		return ExternalDomainClusterSpecific
	}

	if isUniformExternalDomainSpecified {
		return ExternalDomainUniform
	}

	return ExternalDomainNone
}

func isExternalDomainSpecifiedInAnyShardedClusterSpec(mdb mdbv1.MongoDB) bool {
	isExternalDomainSpecifiedForShard := isExternalDomainSpecifiedInShardedClusterSpec(mdb.Spec.ShardSpec)
	isExternalDomainSpecifiedForMongos := isExternalDomainSpecifiedInShardedClusterSpec(mdb.Spec.MongosSpec)
	isExternalDomainSpecifiedForConfigSrv := isExternalDomainSpecifiedInShardedClusterSpec(mdb.Spec.ConfigSrvSpec)

	return isExternalDomainSpecifiedForShard || isExternalDomainSpecifiedForMongos || isExternalDomainSpecifiedForConfigSrv
}

func isExternalDomainSpecifiedInShardedClusterSpec(shardedSpec *mdbv1.ShardedClusterComponentSpec) bool {
	if shardedSpec == nil {
		return false
	}

	return isExternalDomainSpecifiedInClusterSpecList(shardedSpec.ClusterSpecList)
}

func isExternalDomainSpecifiedInClusterSpecList(clusterSpecList mdbv1.ClusterSpecList) bool {
	if len(clusterSpecList) == 0 {
		return false
	}

	return clusterSpecList.IsExternalDomainSpecifiedInClusterSpecList()
}

const (
	CustomRoleNone       = "None"
	CustomRoleEmbedded   = "Embedded"
	CustomRoleReferenced = "Referenced"
)

func getCustomRoles(security *mdbv1.Security) string {
	if security == nil {
		return CustomRoleNone
	}

	if len(security.Roles) > 0 {
		return CustomRoleEmbedded
	}

	if len(security.RoleRefs) > 0 {
		return CustomRoleReferenced
	}

	return CustomRoleNone
}

func getAuthenticationModes(security *mdbv1.Security) []string {
	if security == nil || security.Authentication == nil {
		return nil
	}

	if !security.Authentication.Enabled {
		return nil
	}

	return security.Authentication.GetModes()
}

const (
	ManagedCertificateIssuersBothOperatorManaged  = "bothOperatorManaged"
	ManagedCertificateIssuersServerUserConfigured = "serverUserConfigured"
	ManagedCertificateIssuersClientUserConfigured = "clientUserConfigured"
	ManagedCertificateIssuersBothUserConfigured   = "bothUserConfigured"
)

// populateManagedCertificateFields records whether spec.security.managedCertificate is used and which
// certificate categories reference a user-provided issuer. Nothing is set when the feature is off, so
// the presence of the field is the usage signal.
func populateManagedCertificateFields(props *DeploymentUsageSnapshotProperties, security *mdbv1.Security) {
	if issuers, ok := managedCertificateIssuers(security); ok {
		props.ManagedCertificateIssuers = issuers
	}

	if security == nil || !security.IsManagedCertificateEnabled() {
		return
	}
	mc := security.ManagedCertificate
	props.ManagedCertificateServerDurationSeconds = certificateDurationSeconds(mc.Server)
	props.ManagedCertificateServerRenewBeforeSeconds = certificateRenewBeforeSeconds(mc.Server)
	props.ManagedCertificateClientDurationSeconds = certificateDurationSeconds(mc.Client)
	props.ManagedCertificateClientRenewBeforeSeconds = certificateRenewBeforeSeconds(mc.Client)
}

// populateOmManagedCertificateFields records the managedCertificate signals of the Ops Manager app
// server, its queryable backup daemon and its internally-managed AppDB.
func populateOmManagedCertificateFields(props *DeploymentUsageSnapshotProperties, om *omv1.MongoDBOpsManager) {
	if om.IsManagedCertificateEnabled() {
		cfg := &om.Spec.Security.ManagedCertificate.CertificateConfig
		props.ManagedCertificateIssuers = singleIssuerManagedCertificateValue(cfg)
		props.ManagedCertificateServerDurationSeconds = certificateDurationSeconds(cfg)
		props.ManagedCertificateServerRenewBeforeSeconds = certificateRenewBeforeSeconds(cfg)
	}

	if om.IsBackupManagedCertificateEnabled() {
		cfg := &om.Spec.Backup.ManagedCertificate.CertificateConfig
		props.BackupManagedCertificateIssuers = singleIssuerManagedCertificateValue(cfg)
		props.BackupManagedCertificateDurationSeconds = certificateDurationSeconds(cfg)
		props.BackupManagedCertificateRenewBeforeSeconds = certificateRenewBeforeSeconds(cfg)
	}

	// An external AppDB is a MongoDB resource with its own deployment event, so reporting it here
	// would double count.
	if om.Spec.ExternalAppDBRef == nil && om.Spec.AppDB != nil {
		if issuers, ok := managedCertificateIssuers(om.Spec.AppDB.Security); ok {
			props.AppDBManagedCertificateIssuers = issuers
			mc := om.Spec.AppDB.Security.ManagedCertificate
			props.AppDBManagedCertificateServerDurationSeconds = certificateDurationSeconds(mc.Server)
			props.AppDBManagedCertificateServerRenewBeforeSeconds = certificateRenewBeforeSeconds(mc.Server)
		}
	}
}

// managedCertificateIssuers maps a Security block with server/client certificate categories to a
// telemetry value. ok is false when the feature is off.
func managedCertificateIssuers(security *mdbv1.Security) (string, bool) {
	if security == nil || !security.IsManagedCertificateEnabled() {
		return "", false
	}

	managedCertificate := security.ManagedCertificate
	serverIssuer := hasUserConfiguredIssuer(managedCertificate.Server)
	clientIssuer := hasUserConfiguredIssuer(managedCertificate.Client)

	switch {
	case serverIssuer && clientIssuer:
		return ManagedCertificateIssuersBothUserConfigured, true
	case serverIssuer:
		return ManagedCertificateIssuersServerUserConfigured, true
	case clientIssuer:
		return ManagedCertificateIssuersClientUserConfigured, true
	default:
		return ManagedCertificateIssuersBothOperatorManaged, true
	}
}

// singleIssuerManagedCertificateValue maps a single-issuer certificate config (the Ops Manager
// components) to a telemetry value. Those components only carry server certificates, so a user
// issuer is reported as serverUserConfigured.
func singleIssuerManagedCertificateValue(cfg *mdbv1.CertificateConfig) string {
	if hasUserConfiguredIssuer(cfg) {
		return ManagedCertificateIssuersServerUserConfigured
	}
	return ManagedCertificateIssuersBothOperatorManaged
}

func hasUserConfiguredIssuer(cfg *mdbv1.CertificateConfig) bool {
	return cfg != nil && cfg.IssuerRef != nil
}

// certificateDurationSeconds returns the configured leaf-certificate lifetime in whole seconds,
// or nil when the category or the field is unset so the property stays absent.
func certificateDurationSeconds(cfg *mdbv1.CertificateConfig) *int64 {
	if cfg == nil || cfg.Duration == nil {
		return nil
	}
	seconds := int64(cfg.Duration.Seconds())
	return &seconds
}

// certificateRenewBeforeSeconds returns the configured renewal lead time in whole seconds, or nil
// when the category or the field is unset so the property stays absent.
func certificateRenewBeforeSeconds(cfg *mdbv1.CertificateConfig) *int64 {
	if cfg == nil || cfg.RenewBefore == nil {
		return nil
	}
	seconds := int64(cfg.RenewBefore.Seconds())
	return &seconds
}

func getAuthenticationAgentMode(security *mdbv1.Security) string {
	if security == nil || security.Authentication == nil {
		return ""
	}

	if !security.Authentication.Enabled {
		return ""
	}

	return security.Authentication.Agents.Mode
}

// populateMigrationFields records the migration lifecycle of a VM-to-Kubernetes migration.
//
// Snapshots are point-in-time observations of the Migrating condition, so a single snapshot never
// carries a migration duration. Instead, an active snapshot reports the exact instant the migration
// started and a completed snapshot reports the exact instant it finished, both taken from the
// condition's LastTransitionTime. Duration is derived downstream by aggregating the snapshots of one
// deploymentUID: migrationCompletedAt minus the earliest migrationStartedAt observed for it.
func populateMigrationFields(props *DeploymentUsageSnapshotProperties, conditions []metav1.Condition, externalCount int) {
	cond := meta.FindStatusCondition(conditions, mdbstatus.ConditionMigrating)
	if cond == nil {
		return
	}

	isActive := cond.Status == metav1.ConditionTrue
	isComplete := cond.Status == metav1.ConditionFalse && cond.Reason == string(mdbstatus.MigratingReasonComplete)
	if !isActive && !isComplete {
		return
	}

	props.MigrationPhase = cond.Reason
	props.ExternalMembersCount = new(externalCount)

	if isActive {
		props.MigrationStartedAt = cond.LastTransitionTime.UTC().Format(time.RFC3339)
	} else if isComplete {
		props.MigrationCompletedAt = cond.LastTransitionTime.UTC().Format(time.RFC3339)
	}
}

func resolveExternalAppDBProperties(ctx context.Context, operatorClusterClient kubeclient.Client, ref *omv1.ExternalAppDBRef) AppDBProperties {
	key := kubeclient.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}

	appDBProperties := AppDBProperties{
		ExternalAppDB: ref.Kind,
	}
	if ref.Kind == omv1.ExternalAppDBRefKindMongoDB {
		mdb := &mdbv1.MongoDB{}
		if err := operatorClusterClient.Get(ctx, key, mdb); err != nil {
			Logger.Warnf("Couldn't fetch MongoDB %s/%s for OpsManager external database reference: %v", ref.Namespace, ref.Name, err)
			return appDBProperties
		}

		if mdb.Spec.Backup != nil {
			appDBProperties.BackupMode = string(mdb.Spec.Backup.Mode)
		}
		appDBProperties.ExternalDomains = getExternalDomainGeneric(mdb.Spec.GetExternalDomain(), false)
	} else if ref.Kind == "MongoDBMultiCluster" {
		mdbm := &mdbmultiv1.MongoDBMultiCluster{}
		if err := operatorClusterClient.Get(ctx, key, mdbm); err != nil {
			Logger.Warnf("Couldn't fetch MongoDBMultiCluster %s/%s for OpsManager external database reference: %v", ref.Namespace, ref.Name, err)
			return appDBProperties
		}

		if mdbm.Spec.Backup != nil {
			appDBProperties.BackupMode = string(mdbm.Spec.Backup.Mode)
		}
		isClusterSpecificExternalDomainSpecified := isExternalDomainSpecifiedInClusterSpecList(mdbm.Spec.ClusterSpecList)
		appDBProperties.ExternalDomains = getExternalDomainGeneric(mdbm.Spec.GetExternalDomain(), isClusterSpecificExternalDomainSpecified)
		appDBProperties.Clusters = len(mdbm.Spec.ClusterSpecList)
	}

	return appDBProperties
}
