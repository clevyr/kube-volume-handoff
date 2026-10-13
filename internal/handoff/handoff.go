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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const revisionAnnotation = "deployment.kubernetes.io/revision"

var ErrNoController = errors.New("no controller")

type Handoff struct {
	Client   kubernetes.Interface
	Selector string
	Grace    time.Duration
	DryRun   bool
	Now      func() time.Time
}

type Summary struct {
	// Opted-in pods that are pending past the grace period.
	Stuck int
	// ReplicaSets scaled to zero (or that would be, in dry-run).
	ScaledDown int
	Errors     int
}

// Run checks every opted-in pod once.
func (h *Handoff) Run(ctx context.Context) (Summary, error) {
	var sum Summary
	// Both selectors are applied server-side, so only scheduled pending pods that opted in come back.
	// isStuck still checks phase and node, since the fake clientset ignores field selectors.
	pods, err := h.Client.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		LabelSelector: h.Selector,
		FieldSelector: "status.phase=Pending,spec.nodeName!=",
	})
	if err != nil {
		return sum, fmt.Errorf("list pods: %w", err)
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if !h.isStuck(pod) {
			continue
		}
		sum.Stuck++

		n, err := h.handle(ctx, pod)
		sum.ScaledDown += n
		if err != nil {
			sum.Errors++
			slog.Error("Handoff failed", "namespace", pod.Namespace, "pod", pod.Name, "error", err)
		}
	}
	return sum, nil
}

// isStuck reports whether a pod is scheduled, still pending, past the grace period, and mounts at least one PVC.
func (h *Handoff) isStuck(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodPending || pod.Spec.NodeName == "" {
		return false
	}
	if h.Now().Sub(pod.CreationTimestamp.Time) < h.Grace {
		return false
	}
	return len(claimNames(pod)) != 0
}

// handle scales down the old ReplicaSets holding the pod's RWO volumes on other nodes.
// It returns how many ReplicaSets were scaled down.
func (h *Handoff) handle(ctx context.Context, pod *corev1.Pod) (int, error) {
	log := slog.With("namespace", pod.Namespace, "pod", pod.Name, "node", pod.Spec.NodeName)

	newRS, deploy, err := h.owners(ctx, pod)
	if err != nil {
		log.Debug("Skipping pod without a Deployment", "reason", err)
		return 0, nil
	}
	log = log.With("deployment", deploy.Name)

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
			hlog.Info("Volume holder is already terminating")
			return 0, nil
		}

		rs := metav1.GetControllerOf(holder)
		if rs == nil || rs.Kind != "ReplicaSet" || rs.Name == newRS.Name {
			hlog.Warn("Volume is held by a pod outside this rollout")
			return 0, nil
		}
		oldRS, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, rs.Name, metav1.GetOptions{})
		if err != nil {
			return 0, fmt.Errorf("get ReplicaSet %s: %w", rs.Name, err)
		}
		if d := metav1.GetControllerOf(oldRS); d == nil || d.UID != deploy.UID {
			hlog.Warn("Volume is held by a pod from another Deployment")
			return 0, nil
		}
		if !slices.Contains(oldRSNames, oldRS.Name) {
			oldRSNames = append(oldRSNames, oldRS.Name)
		}
	}

	var scaled int
	for _, name := range oldRSNames {
		rlog := log.With("replicaset", name)
		if h.DryRun {
			rlog.Info("Would scale old ReplicaSet to 0 (dry run)")
			scaled++
			continue
		}

		patch := []byte(`{"spec":{"replicas":0}}`)
		_, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).
			Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			return scaled, fmt.Errorf("scale ReplicaSet %s: %w", name, err)
		}
		rlog.Info("Scaled old ReplicaSet to 0 to release volume")
		scaled++
	}
	return scaled, nil
}

// owners returns the pod's ReplicaSet and that ReplicaSet's Deployment.
func (h *Handoff) owners(ctx context.Context, pod *corev1.Pod) (*appsv1.ReplicaSet, *appsv1.Deployment, error) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil || ref.Kind != "ReplicaSet" {
		return nil, nil, fmt.Errorf("%w: pod is not owned by a ReplicaSet", ErrNoController)
	}
	rs, err := h.Client.AppsV1().ReplicaSets(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("get ReplicaSet: %w", err)
	}

	ref = metav1.GetControllerOf(rs)
	if ref == nil || ref.Kind != "Deployment" {
		return nil, nil, fmt.Errorf("%w: ReplicaSet is not owned by a Deployment", ErrNoController)
	}
	deploy, err := h.Client.AppsV1().Deployments(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("get Deployment: %w", err)
	}
	return rs, deploy, nil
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
