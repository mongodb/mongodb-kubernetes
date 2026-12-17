// mongodb-reporter publishes the automation agent's execution state, read from its health status file, as
// an annotation on its own Pod. The headless restart coordinator (KUBE-538) reads that annotation to decide
// when a Pod may be replaced, instead of talking to Ops Manager.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/pkg/reporter"
)

const defaultHealthFilePath = "/var/log/mongodb-mms-automation/healthstatus/agent-health-status.json"

func main() {
	healthFile := flag.String("health-file", defaultHealthFilePath, "path of the agent health status file the agent writes")
	pollInterval := flag.Duration("poll-interval", 10*time.Second, "how often to read the health status file")
	heartbeatInterval := flag.Duration("heartbeat-interval", 30*time.Second, "how often to re-patch an unchanged annotation while the agent keeps writing the file")
	debug := flag.Bool("debug", false, "log the reads and patches too")
	flag.Parse()

	log := newLogger(*debug)
	defer func() { _ = log.Sync() }()

	if *pollInterval <= 0 || *heartbeatInterval <= 0 {
		log.Fatal("-poll-interval and -heartbeat-interval must be positive")
	}

	podName := os.Getenv("POD_NAME")
	podNamespace := os.Getenv("POD_NAMESPACE")
	podUID := os.Getenv("POD_UID")
	if podName == "" || podNamespace == "" || podUID == "" {
		log.Fatal("POD_NAME, POD_NAMESPACE and POD_UID must be set, typically from the downward API")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatalf("building the in-cluster config: %v", err)
	}
	// Without a timeout a hung API server connection blocks the single report loop, and the annotation goes stale.
	config.Timeout = *pollInterval
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatalf("building the Kubernetes client: %v", err)
	}

	reporter.New(client, reporter.Config{
		HealthFilePath:    *healthFile,
		PodName:           podName,
		PodNamespace:      podNamespace,
		PodUID:            podUID,
		PollInterval:      *pollInterval,
		HeartbeatInterval: *heartbeatInterval,
	}, log).Run(ctx)
}

func newLogger(debug bool) *zap.SugaredLogger {
	level := zapcore.InfoLevel
	if debug {
		level = zapcore.DebugLevel
	}
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(level)
	log, err := cfg.Build()
	if err != nil {
		panic(err)
	}
	return log.Sugar()
}
