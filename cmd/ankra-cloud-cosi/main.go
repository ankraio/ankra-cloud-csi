// Command ankra-cloud-cosi is the COSI driver cosi.ankra.cloud: one replica next to the objectstorage provisioner
// sidecar, which turns BucketClaims and BucketAccesses into the driver's calls over a unix socket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ankraio/ankra-cloud-csi/internal/cloud"
	"github.com/ankraio/ankra-cloud-csi/internal/cosi"
	"github.com/ankraio/ankra-cloud-csi/internal/driver"
)

// version is set at build time with -ldflags "-X main.version=…".
var version = "dev"

func main() {
	if runError := run(); runError != nil {
		fmt.Fprintln(os.Stderr, "ankra-cloud-cosi:", runError)
		os.Exit(1)
	}
}

func run() error {
	defaultEndpoint := os.Getenv("COSI_ENDPOINT")
	if defaultEndpoint == "" {
		defaultEndpoint = cosi.DefaultEndpoint
	}
	endpoint := flag.String("endpoint", defaultEndpoint, "COSI endpoint (unix:// or tcp://); COSI_ENDPOINT when set")
	reapInterval := flag.Duration("reap-interval", cosi.DefaultReapInterval,
		"how often to revoke the bucket keys whose BucketAccess is gone or being deleted; 0 never looks")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("driver", cosi.Name)
	api, clientError := cloud.NewClient(cloud.Configuration{
		Endpoint:     os.Getenv("ANKRA_CLOUD_API_URL"),
		Token:        os.Getenv("ANKRA_CLOUD_TOKEN"),
		CABundlePath: os.Getenv("ANKRA_CLOUD_CA_BUNDLE"),
		UserAgent:    "ankra-cloud-cosi/" + version,
	})
	if clientError != nil {
		return clientError
	}
	options := cosi.Options{API: api, Logger: logger}
	inCluster(&options, logger)
	cosiDriver, driverError := cosi.New(options)
	if driverError != nil {
		return driverError
	}
	listener, listenError := driver.Listen(*endpoint)
	if listenError != nil {
		return listenError
	}
	server := cosiDriver.NewServer()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go cosiDriver.RunReaper(ctx, *reapInterval)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		logger.Info("stopping")
		stop()
		server.GracefulStop()
	}()
	logger.Info("serving", "endpoint", *endpoint, "version", version)
	if serveError := server.Serve(listener); serveError != nil && !errors.Is(serveError, context.Canceled) {
		return serveError
	}
	return nil
}

// inCluster lets the driver read the cluster's BucketAccesses with its service account, and tags its keys with that
// service account, so it can find and revoke the keys whose BucketAccess is gone. Outside a pod, or without the
// service account's token, the driver runs without either: it names keys after their BucketAccess alone and revokes
// only the keys the sidecar names.
func inCluster(options *cosi.Options, logger *slog.Logger) {
	accesses, accessesError := cosi.NewInClusterBucketAccesses()
	if accessesError != nil {
		logger.Warn("the driver cannot read BucketAccesses: a key whose BucketAccess was deleted while it was granted stays until revoked by hand",
			"error", accessesError)
		return
	}
	options.BucketAccesses = accesses
	uid, uidError := accesses.ServiceAccountUID()
	if uidError != nil {
		logger.Warn("the driver cannot tell its keys from another cluster's: keys are named after their BucketAccess alone",
			"error", uidError)
		return
	}
	options.InstallationTag = cosi.InstallationTag(uid)
	logger.Info("keys are named after their BucketAccess and this installation", "installation_tag", options.InstallationTag)
}
