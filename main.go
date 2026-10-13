package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/clevyr/kube-volume-handoff/internal/config"
	"github.com/clevyr/kube-volume-handoff/internal/handoff"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

func main() {
	if err := run(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run() error {
	conf, err := config.Load()
	if err != nil {
		return err
	}
	slog.SetDefault(conf.NewLogger(os.Stderr))

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	client, err := newKubeClient()
	if err != nil {
		return err
	}

	if conf.DryRun {
		slog.Warn("Dry run: no ReplicaSets will be scaled down")
	}

	h := &handoff.Handoff{
		Client:   client,
		Selector: conf.Selector,
		Grace:    conf.GracePeriod,
		DryRun:   conf.DryRun,
		Now:      time.Now,
	}

	slog.Info("Watching for stuck rollouts",
		"selector", conf.Selector,
		"grace_period", conf.GracePeriod.String(),
		"interval", conf.Interval.String(),
	)

	ticker := time.NewTicker(conf.Interval)
	defer ticker.Stop()
	for {
		sum, err := h.Run(ctx)
		switch {
		case err != nil:
			slog.Error("Check failed", "error", err)
		case sum.Stuck != 0 || sum.Errors != 0:
			slog.Info("Check finished", "stuck", sum.Stuck, "scaled_down", sum.ScaledDown, "errors", sum.Errors)
		default:
			slog.Debug("Check finished", "stuck", 0)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// newKubeClient builds a client from the kubeconfig if available, otherwise from the in-cluster environment.
func newKubeClient() (kubernetes.Interface, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})

	restConfig, err := kubeConfig.ClientConfig()
	if err != nil {
		restConfig, err = rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("load kubeconfig: %w", err)
		}
	}
	restConfig.UserAgent = "kube-volume-handoff"
	restConfig.ContentType = runtime.ContentTypeProtobuf
	restConfig.AcceptContentTypes = runtime.ContentTypeProtobuf + "," + runtime.ContentTypeJSON

	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return client, nil
}
