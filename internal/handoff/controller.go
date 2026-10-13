package handoff

import (
	"context"
	"errors"
	"log/slog"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

var ErrCacheSync = errors.New("cache did not sync")

// Run watches scheduled pending pods and opted-in Deployments, and calls Sync for each affected pod until ctx is
// canceled.
func (h *Handoff) Run(ctx context.Context) error {
	podFactory := informers.NewSharedInformerFactoryWithOptions(h.Client, 0,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = podSelector
		}),
	)
	pods := podFactory.Core().V1().Pods()

	deployFactory := informers.NewSharedInformerFactoryWithOptions(h.Client, 0,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.LabelSelector = h.Selector
		}),
	)
	deploys := deployFactory.Apps().V1().Deployments()
	h.deployments = deploys.Lister()

	queue := workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[cache.ObjectName](),
		workqueue.TypedRateLimitingQueueConfig[cache.ObjectName]{Name: "kube-volume-handoff"},
	)
	defer queue.ShutDown()

	enqueuePod := func(obj any) {
		if name, err := cache.ObjectToName(obj); err == nil {
			queue.Add(name)
		}
	}
	if _, err := pods.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    enqueuePod,
		UpdateFunc: func(_, obj any) { enqueuePod(obj) },
	}); err != nil {
		return err
	}

	// A Deployment that opts in, unpauses, or starts a new revision can turn an already-pending pod into one we act
	// on, without the pod itself changing. Recheck the namespace's pending pods; there are rarely more than a few.
	enqueueNamespace := func(obj any) {
		deploy, ok := obj.(*appsv1.Deployment)
		if !ok {
			return
		}
		list, err := pods.Lister().Pods(deploy.Namespace).List(labels.Everything())
		if err != nil {
			return
		}
		for _, pod := range list {
			queue.Add(cache.MetaObjectToName(pod))
		}
	}
	if _, err := deploys.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: enqueueNamespace,
		UpdateFunc: func(oldObj, newObj any) {
			// Status updates are frequent during a rollout; only spec changes matter.
			oldDeploy, ok1 := oldObj.(*appsv1.Deployment)
			newDeploy, ok2 := newObj.(*appsv1.Deployment)
			if ok1 && ok2 && oldDeploy.Generation != newDeploy.Generation {
				enqueueNamespace(newObj)
			}
		},
	}); err != nil {
		return err
	}

	podFactory.Start(ctx.Done())
	deployFactory.Start(ctx.Done())
	defer podFactory.Shutdown()
	defer deployFactory.Shutdown()
	if !cache.WaitForCacheSync(ctx.Done(), pods.Informer().HasSynced, deploys.Informer().HasSynced) {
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
		// Gone from the cache: deleted or started.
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
