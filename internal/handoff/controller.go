package handoff

import (
	"context"
	"errors"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

var ErrCacheSync = errors.New("pod cache did not sync")

// Run watches opted-in pending pods and calls Sync for each until ctx is canceled.
// Resync re-delivers every cached pod periodically, so pods skipped earlier get another look.
func (h *Handoff) Run(ctx context.Context, resync time.Duration) error {
	factory := informers.NewSharedInformerFactoryWithOptions(h.Client, resync,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = h.Selector
			opts.FieldSelector = podSelector
		}),
	)
	pods := factory.Core().V1().Pods()

	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[cache.ObjectName](),
		workqueue.TypedRateLimitingQueueConfig[cache.ObjectName]{Name: "kube-volume-handoff"},
	)
	defer queue.ShutDown()

	enqueue := func(obj any) {
		if name, err := cache.ObjectToName(obj); err == nil {
			queue.Add(name)
		}
	}
	if _, err := pods.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    enqueue,
		UpdateFunc: func(_, obj any) { enqueue(obj) },
	}); err != nil {
		return err
	}

	factory.Start(ctx.Done())
	defer factory.Shutdown()
	if !cache.WaitForCacheSync(ctx.Done(), pods.Informer().HasSynced) {
		if ctx.Err() != nil {
			return nil
		}
		return ErrCacheSync
	}

	go func() {
		<-ctx.Done()
		queue.ShutDown()
	}()
	for h.processNext(ctx, queue, pods.Lister()) {
	}
	return nil
}

func (h *Handoff) processNext(
	ctx context.Context,
	queue workqueue.TypedRateLimitingInterface[cache.ObjectName],
	lister corelisters.PodLister,
) bool {
	name, shutdown := queue.Get()
	if shutdown {
		return false
	}
	defer queue.Done(name)

	pod, err := lister.Pods(name.Namespace).Get(name.Name)
	if err != nil {
		// Gone from the cache: deleted, started, or no longer opted in.
		if !apierrors.IsNotFound(err) {
			slog.Error("Get pod from cache", "namespace", name.Namespace, "pod", name.Name, "error", err)
		}
		queue.Forget(name)
		return true
	}

	wait, err := h.Sync(ctx, pod)
	switch {
	case err != nil:
		slog.Error("Handoff failed", "namespace", name.Namespace, "pod", name.Name, "error", err)
		queue.AddRateLimited(name)
	case wait > 0:
		queue.Forget(name)
		queue.AddAfter(name, wait)
	default:
		queue.Forget(name)
	}
	return true
}
