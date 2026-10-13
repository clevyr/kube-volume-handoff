package handoff

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

const (
	ns       = "site"
	app      = "wordpress"
	selector = "volume-handoff.clevyr.com/enabled=true"
)

var now = time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)

type fixture struct {
	deploy *appsv1.Deployment
	oldRS  *appsv1.ReplicaSet
	newRS  *appsv1.ReplicaSet
	oldPod *corev1.Pod
	newPod *corev1.Pod
	pvc    *corev1.PersistentVolumeClaim
}

// newFixture models a rollout of a single-replica Deployment where the new pod landed on node-b
// while the old pod still holds the volume on node-a.
func newFixture() *fixture {
	f := &fixture{}
	f.deploy = &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: app, Namespace: ns, UID: "deploy-uid",
			Annotations: map[string]string{revisionAnnotation: "2"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType},
		},
	}
	f.oldRS = newRS(f.deploy, "wordpress-old", "1")
	f.newRS = newRS(f.deploy, "wordpress-new", "2")
	f.oldPod = newPod(f.oldRS, "wordpress-old-abc", "node-a", corev1.PodRunning, now.Add(-24*time.Hour))
	f.newPod = newPod(f.newRS, "wordpress-new-def", "node-b", corev1.PodPending, now.Add(-5*time.Minute))
	f.pvc = &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: app, Namespace: ns},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		},
	}
	return f
}

func newRS(d *appsv1.Deployment, name, revision string) *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, UID: types.UID(name + "-uid"),
			Annotations:     map[string]string{revisionAnnotation: revision},
			OwnerReferences: []metav1.OwnerReference{ownerRef("Deployment", d.Name, d.UID)},
		},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](1)},
	}
}

func newPod(rs *appsv1.ReplicaSet, name, node string, phase corev1.PodPhase, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, UID: types.UID(name + "-uid"),
			CreationTimestamp: metav1.NewTime(created),
			Labels:            map[string]string{"volume-handoff.clevyr.com/enabled": "true"},
			OwnerReferences:   []metav1.OwnerReference{ownerRef("ReplicaSet", rs.Name, rs.UID)},
		},
		Spec: corev1.PodSpec{
			NodeName: node,
			Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: app},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func ownerRef(kind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{Kind: kind, Name: name, UID: uid, Controller: ptr.To(true)}
}

func (f *fixture) run(t *testing.T, dryRun bool) (Summary, *fake.Clientset) {
	t.Helper()
	objs := []runtime.Object{f.deploy, f.oldRS, f.newRS, f.oldPod, f.newPod, f.pvc}
	client := fake.NewClientset(objs...)
	h := &Handoff{
		Client:   client,
		Selector: selector,
		Grace:    time.Minute,
		DryRun:   dryRun,
		Now:      func() time.Time { return now },
	}
	sum, err := h.Run(t.Context())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return sum, client
}

func oldReplicas(t *testing.T, client *fake.Clientset) int32 {
	t.Helper()
	rs, err := client.AppsV1().ReplicaSets(ns).Get(t.Context(), "wordpress-old", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return *rs.Spec.Replicas
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(f *fixture)
		dryRun     bool
		wantStuck  int
		wantScaled int
		wantOld    int32
	}{
		{name: "stuck rollout scales down old ReplicaSet", wantStuck: 1, wantScaled: 1, wantOld: 0},
		{name: "dry run changes nothing", dryRun: true, wantStuck: 1, wantScaled: 1, wantOld: 1},
		{
			name:    "within grace period",
			mutate:  func(f *fixture) { f.newPod.CreationTimestamp = metav1.NewTime(now.Add(-30 * time.Second)) },
			wantOld: 1,
		},
		{
			name:    "new pod not scheduled yet",
			mutate:  func(f *fixture) { f.newPod.Spec.NodeName = "" },
			wantOld: 1,
		},
		{
			name:    "new pod running",
			mutate:  func(f *fixture) { f.newPod.Status.Phase = corev1.PodRunning },
			wantOld: 1,
		},
		{
			name:      "same node can share the volume",
			mutate:    func(f *fixture) { f.newPod.Spec.NodeName = "node-a" },
			wantStuck: 1, wantOld: 1,
		},
		{
			name: "RWX volume",
			mutate: func(f *fixture) {
				f.pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
			},
			wantStuck: 1, wantOld: 1,
		},
		{
			name: "Recreate strategy",
			mutate: func(f *fixture) {
				f.deploy.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
			},
			wantStuck: 1, wantOld: 1,
		},
		{
			name:      "paused Deployment",
			mutate:    func(f *fixture) { f.deploy.Spec.Paused = true },
			wantStuck: 1, wantOld: 1,
		},
		{
			name:      "pending pod from an old revision",
			mutate:    func(f *fixture) { f.deploy.Annotations[revisionAnnotation] = "3" },
			wantStuck: 1, wantOld: 1,
		},
		{
			name: "holder already terminating",
			mutate: func(f *fixture) {
				f.oldPod.DeletionTimestamp = ptr.To(metav1.NewTime(now))
				f.oldPod.Finalizers = []string{"test"}
			},
			wantStuck: 1, wantOld: 1,
		},
		{
			name: "holder belongs to another Deployment",
			mutate: func(f *fixture) {
				f.oldRS.OwnerReferences = []metav1.OwnerReference{ownerRef("Deployment", "other", "other-uid")}
			},
			wantStuck: 1, wantOld: 1,
		},
		{
			name: "pod not opted in",
			mutate: func(f *fixture) {
				f.newPod.Labels = nil
			},
			wantOld: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			if tt.mutate != nil {
				tt.mutate(f)
			}
			sum, client := f.run(t, tt.dryRun)
			if sum.Stuck != tt.wantStuck {
				t.Errorf("Stuck = %d, want %d", sum.Stuck, tt.wantStuck)
			}
			if sum.ScaledDown != tt.wantScaled {
				t.Errorf("ScaledDown = %d, want %d", sum.ScaledDown, tt.wantScaled)
			}
			if sum.Errors != 0 {
				t.Errorf("Errors = %d, want 0", sum.Errors)
			}
			if got := oldReplicas(t, client); got != tt.wantOld {
				t.Errorf("old ReplicaSet replicas = %d, want %d", got, tt.wantOld)
			}
		})
	}
}
