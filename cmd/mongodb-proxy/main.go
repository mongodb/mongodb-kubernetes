// mongodb-proxy is PID 1 of the `mongodb` container. It starts and stops one mongod/mongos child
// on request of the automation agent. See pkg/mongodbproxy.
package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/mongodb/mongodb-kubernetes/pkg/mongodbproxy"
)

const (
	defaultShutdownDrain = 15 * time.Second
	defaultQuietWindow   = 2 * time.Second
)

func main() {
	// The process API has no authentication. Access to the Unix socket is the authorization boundary: the socket
	// lives in a pod-local emptyDir mounted only in the Agent and database containers, and the proxy never listens
	// on TCP.
	//
	// Socket access: 0600 blocks an Agent with a different UID from connecting. Mode 0666 allows the
	// connection without requiring a shared group.
	//
	// Keyfile access: mongod must read the Agent-owned 0600 keyfile when using keyfile authentication,
	// so the operator requires matching UIDs. X.509 does not use the keyfile, so it skips the UID check.
	listen := flag.String("listen", "unix:///var/run/mongodb-proxy/proxy.sock", "address of the process API: unix:///absolute/path.sock (mode 0666)")
	debug := flag.Bool("debug", false, "log the status requests too")
	flag.Parse()

	log := newLogger(*debug)
	defer func() { _ = log.Sync() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := run(ctx, log, *listen, defaultShutdownDrain, defaultQuietWindow); err != nil {
		log.Errorw("proxy failed", "error", err)
		_ = log.Sync()
		os.Exit(1)
	}
}

func run(ctx context.Context, log *zap.SugaredLogger, listen string, maxDrain, quietWindow time.Duration) error {
	if logPath := os.Getenv("MDB_LOG_FILE_MONGODB"); logPath != "" {
		stopTail := followLog(log, logPath)
		defer stopTail()
	}

	listener, err := mongodbproxy.Listen(listen)
	if err != nil {
		return err
	}
	// Serve closes the listener, which also removes the socket file. This covers the early returns before it.
	defer func() { _ = listener.Close() }()

	sup := mongodbproxy.NewSupervisor(os.Environ(), log)

	var draining atomic.Bool
	observed := make(chan struct{}, 1)
	inner := mongodbproxy.NewHandler(sup, log)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exited := draining.Load()
		inner.ServeHTTP(w, r)
		if exited && (r.Method == http.MethodGet || r.URL.Path == "/v1/process/stop") {
			select {
			case observed <- struct{}{}:
			default:
			}
		}
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Infow("process API listening", "address", listen)
		if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Infow("termination signal received, stopping the child")
	if err := sup.Terminate(context.Background()); err != nil {
		log.Warnw("terminating the child", "error", err)
	}
	if maxDrain > 0 && sup.Status().State != mongodbproxy.StateIdle {
		draining.Store(true)
		drainAfterTerminate(log, observed, serveErr, maxDrain, quietWindow)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// drainAfterTerminate keeps the Unix socket serving the exited child status after SIGTERM so an
// automation agent running StopMongo does not hit ENOENT on proxy.sock and hang until SIGKILL.
// Once a status or stop request observes the exited state, it exits after quietWindow of inactivity
// (bounded by maxDrain).
func drainAfterTerminate(log *zap.SugaredLogger, observed <-chan struct{}, serveErr <-chan error, maxDrain, quietWindow time.Duration) {
	maxTimer := time.NewTimer(maxDrain)
	defer maxTimer.Stop()

	var quietTimer *time.Timer
	var quietCh <-chan time.Time
	defer func() {
		if quietTimer != nil {
			quietTimer.Stop()
		}
	}()

	for {
		select {
		case err := <-serveErr:
			log.Warnw("server stopped during shutdown drain", "error", err)
			return
		case <-maxTimer.C:
			log.Infow("shutdown drain window elapsed", "maxDrain", maxDrain.String())
			return
		case <-quietCh:
			log.Infow("shutdown drain complete after client observed exit", "quietWindow", quietWindow.String())
			return
		case <-observed:
			if quietWindow <= 0 {
				return
			}
			if quietTimer == nil {
				quietTimer = time.NewTimer(quietWindow)
				quietCh = quietTimer.C
			} else {
				quietTimer.Reset(quietWindow)
			}
		}
	}
}

// followLog copies the mongod log to stdout while the proxy runs. mongod writes its log to a file, and a container
// log has only stdout and stderr. tail -F reopens the file by name when mongod renames it at start and on rotation,
// and waits while the file does not exist. -n0 skips the lines of an earlier run.
func followLog(log *zap.SugaredLogger, path string) (stop func()) {
	// #nosec G702 -- Uses the fixed tail executable and direct arguments, without a shell.
	tail := exec.Command("tail", "-F", "-n0", path)
	tail.Stdout, tail.Stderr = os.Stdout, os.Stderr
	if err := tail.Start(); err != nil {
		log.Warnw("the mongod log is not copied to stdout", "path", path, "error", err)
		return func() {}
	}
	return func() {
		// tail exits on SIGTERM without a last read. One second covers its polling interval on a network file
		// system, so the last lines of mongod are copied first. Best effort: nothing confirms the read.
		time.Sleep(time.Second)
		_ = tail.Process.Signal(syscall.SIGTERM)
		_ = tail.Wait()
	}
}

func newLogger(debug bool) *zap.SugaredLogger {
	level := zapcore.InfoLevel
	if debug {
		level = zapcore.DebugLevel
	}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(os.Stderr), level)
	return zap.New(core, zap.Fields(zap.String("component", "proxy"))).Sugar()
}
