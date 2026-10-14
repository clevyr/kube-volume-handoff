// Package handoff unsticks Deployment rollouts that are blocked on a ReadWriteOnce volume.
//
// A RollingUpdate starts the new pod before stopping the old one. With an RWO volume that only works when both pods
// land on the same node. If the new pod is scheduled elsewhere (old node cordoned, full, etc.), it waits forever for
// the volume to detach, and the old pod is never stopped because the new one never becomes ready.
//
// When that happens, the old ReplicaSet is scaled to zero. The volume detaches, attaches to the new pod's node, and the
// rollout finishes. The Deployment controller only ever scales old ReplicaSets down during a rolling update, so it does
// not undo this.
package handoff

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	appslisters "k8s.io/client-go/listers/apps/v1"
)

const revisionAnnotation = "deployment.kubernetes.io/revision"

var ErrNoController = errors.New("no controller")

type Handoff struct {
	Client kubernetes.Interface
	// Label selector for Deployments that opt in.
	Selector string
	Grace    time.Duration
	DryRun   bool
	Now      func() time.Time

	// Opted-in Deployments. Set by Run.
	deployments appslisters.DeploymentLister
}

// podSelector limits the watch to scheduled pods that haven't started.
const podSelector = "status.phase=Pending,spec.nodeName!="

// blockedRecheck is how long to wait before checking a pod again when its volume is held by a pod outside the rollout,
// like a backup Job. Nothing about the stuck pod or its Deployment changes when that pod finishes, so poll for it.
const blockedRecheck = 30 * time.Second

// Sync checks one pod and hands its volumes over if it is stuck.
// It returns how long to wait before checking again, or 0 when no recheck is needed.
func (h *Handoff) Sync(ctx context.Context, pod *corev1.Pod) (time.Duration, error) {
	// Phase and node are rechecked here because the fake clientset ignores field selectors.
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodPending || pod.Spec.NodeName == "" ||
		len(claimNames(pod)) == 0 {
		return 0, nil
	}
	deploy := h.deploymentFor(pod)
	if deploy == nil {
		return 0, nil
	}
	if wait := h.Grace - h.Now().Sub(pod.CreationTimestamp.Time); wait > 0 {
		return wait, nil
	}
	return h.handle(ctx, pod, deploy)
}

// deploymentFor returns the opted-in Deployment that owns the pod, or nil.
// It only reads the cache, so pods that didn't opt in cost no API calls.
// ReplicaSets are named "<deployment>-<pod-template-hash>"; handle confirms ownership against the live ReplicaSet.
func (h *Handoff) deploymentFor(pod *corev1.Pod) *appsv1.Deployment {
	ref := metav1.GetControllerOf(pod)
	if ref == nil || ref.Kind != "ReplicaSet" {
		return nil
	}
	i := strings.LastIndex(ref.Name, "-")
	if i <= 0 {
		return nil
	}
	deploy, err := h.deployments.Deployments(pod.Namespace).Get(ref.Name[:i])
	if err != nil {
		if !apierrors.IsNotFound(err) {
			slog.Error("Get Deployment from cache", "namespace", pod.Namespace, "pod", pod.Name, "error", err)
		}
		return nil
	}
	return deploy
}

// handle scales down the old ReplicaSets holding the pod's RWO volumes on other nodes.
// Like Sync, it returns how long to wait before checking again.
func (h *Handoff) handle(ctx context.Context, pod *corev1.Pod, deploy *appsv1.Deployment) (time.Duration, error) {
	log := slog.With("namespace", pod.Namespace, "pod", pod.Name, "node", pod.Spec.NodeName, "deployment", deploy.Name)

	newRS, err := h.podReplicaSet(ctx, pod, deploy)
	if err != nil {
		if errors.Is(err, ErrNoController) {
			log.Debug("Skipping pod", "reason", err)
			return 0, nil
		}
		return 0, err
	}

	switch {
	case deploy.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType:
		log.Debug("Skipping Deployment that is not RollingUpdate")
		return 0, nil
	case deploy.Spec.Paused:
		log.Debug("Skipping paused Deployment")
		return 0, nil
	case newRS.Annotations[revisionAnnotation] != deploy.Annotations[revisionAnnotation]:
		log.Debug("Skipping pod that is not from the current ReplicaSet")
		return 0, nil
	}

	claims, err := h.rwoClaims(ctx, pod)
	if err != nil {
		return 0, err
	}
	if len(claims) == 0 {
		return 0, nil
	}

	siblings, err := h.Client.CoreV1().Pods(pod.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("list pods: %w", err)
	}

	// Collect old ReplicaSets that hold one of the claims on a different node.
	// Bail out if anything else holds one: that is not a rollout we own.
	var oldRSNames []string
	for i := range siblings.Items {
		holder := &siblings.Items[i]
		if holder.UID == pod.UID || holder.Spec.NodeName == "" || holder.Spec.NodeName == pod.Spec.NodeName ||
			holder.Status.Phase == corev1.PodSucceeded || holder.Status.Phase == corev1.PodFailed ||
			!slices.ContainsFunc(claimNames(holder), func(c string) bool { return slices.Contains(claims, c) }) {
			continue
		}

		hlog := log.With("holder", holder.Name, "holder_node", holder.Spec.NodeName)
		if holder.DeletionTimestamp != nil {
			hlog.Debug("Volume holder is already terminating")
			return blockedRecheck, nil
		}

		rs := metav1.GetControllerOf(holder)
		if rs == nil || rs.Kind != "ReplicaSet" || rs.Name == newRS.Name {
			hlog.Info("Volume is held by a pod outside this rollout, checking again later")
			return blockedRecheck, nil
		}
		oldRS, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, rs.Name, metav1.GetOptions{})
		if err != nil {
			return 0, fmt.Errorf("get ReplicaSet %s: %w", rs.Name, err)
		}
		if d := metav1.GetControllerOf(oldRS); d == nil || d.UID != deploy.UID {
			hlog.Warn("Volume is held by a pod from another Deployment, checking again later")
			return blockedRecheck, nil
		}
		if !slices.Contains(oldRSNames, oldRS.Name) {
			oldRSNames = append(oldRSNames, oldRS.Name)
		}
	}

	for _, name := range oldRSNames {
		rlog := log.With("replicaset", name)
		if h.DryRun {
			rlog.Info("Would scale old ReplicaSet to 0 (dry run)")
			continue
		}

		patch := []byte(`{"spec":{"replicas":0}}`)
		_, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).
			Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			return 0, fmt.Errorf("scale ReplicaSet %s: %w", name, err)
		}
		rlog.Info("Scaled old ReplicaSet to 0 to release volume")
	}
	return 0, nil
}

// podReplicaSet returns the pod's ReplicaSet, confirming the Deployment owns it.
func (h *Handoff) podReplicaSet(
	ctx context.Context, pod *corev1.Pod, deploy *appsv1.Deployment,
) (*appsv1.ReplicaSet, error) {
	ref := metav1.GetControllerOf(pod)
	rs, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get ReplicaSet: %w", err)
	}
	if owner := metav1.GetControllerOf(rs); owner == nil || owner.UID != deploy.UID {
		return nil, fmt.Errorf("%w: ReplicaSet is not owned by Deployment %s", ErrNoController, deploy.Name)
	}
	return rs, nil
}

// rwoClaims returns the pod's claims that can only attach to one node at a time.
func (h *Handoff) rwoClaims(ctx context.Context, pod *corev1.Pod) ([]string, error) {
	var claims []string
	for _, name := range claimNames(pod) {
		pvc, err := h.Client.CoreV1().PersistentVolumeClaims(pod.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("get PVC %s: %w", name, err)
		}
		modes := pvc.Spec.AccessModes
		if slices.Contains(modes, corev1.ReadWriteOnce) && !slices.Contains(modes, corev1.ReadWriteMany) {
			claims = append(claims, name)
		}
	}
	return claims, nil
}

func claimNames(pod *corev1.Pod) []string {
	var names []string
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			names = append(names, v.PersistentVolumeClaim.ClaimName)
		}
	}
	return names
}
