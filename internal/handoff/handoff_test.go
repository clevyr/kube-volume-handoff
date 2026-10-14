package handoff

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	appslisters "k8s.io/client-go/listers/apps/v1"
	"k8s.io/client-go/tools/cache"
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
	// Other pods in the namespace, like a backup Job mounting the same volume.
	others []*corev1.Pod
}

// newFixture models a rollout of a single-replica Deployment where the new pod landed on node-b
// while the old pod still holds the volume on node-a.
func newFixture() *fixture {
	f := &fixture{}
	f.deploy = &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: app, Namespace: ns, UID: "deploy-uid", Generation: 1,
			Labels:      map[string]string{"volume-handoff.clevyr.com/enabled": "true"},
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

func (f *fixture) client() *fake.Clientset {
	objs := make([]runtime.Object, 0, 6+len(f.others))
	objs = append(objs, f.deploy, f.oldRS, f.newRS, f.oldPod, f.newPod, f.pvc)
	for _, pod := range f.others {
		objs = append(objs, pod)
	}
	return fake.NewClientset(objs...)
}

func (f *fixture) handoff(client *fake.Clientset, dryRun bool) *Handoff {
	return &Handoff{
		Client:   client,
		Selector: selector,
		Grace:    time.Minute,
		DryRun:   dryRun,
		Now:      func() time.Time { return now },
	}
}

// deploymentLister mimics Run's label-filtered Deployment cache.
func (f *fixture) deploymentLister(t *testing.T) appslisters.DeploymentLister {
	t.Helper()
	indexer := cache.NewIndexer(
		cache.MetaNamespaceKeyFunc,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc},
	)
	sel, err := labels.Parse(selector)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Matches(labels.Set(f.deploy.Labels)) {
		if err := indexer.Add(f.deploy); err != nil {
			t.Fatal(err)
		}
	}
	return appslisters.NewDeploymentLister(indexer)
}

func oldReplicas(t *testing.T, client *fake.Clientset) int32 {
	t.Helper()
	rs, err := client.AppsV1().ReplicaSets(ns).Get(t.Context(), "wordpress-old", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return *rs.Spec.Replicas
}

func TestSync(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(f *fixture)
		dryRun      bool
		wantRequeue time.Duration
		wantOld     int32
	}{
		{name: "stuck rollout scales down old ReplicaSet", wantOld: 0},
		{name: "dry run changes nothing", dryRun: true, wantOld: 1},
		{
			name:        "within grace period requeues",
			mutate:      func(f *fixture) { f.newPod.CreationTimestamp = metav1.NewTime(now.Add(-20 * time.Second)) },
			wantRequeue: 40 * time.Second,
			wantOld:     1,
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
			name:    "same node can share the volume",
			mutate:  func(f *fixture) { f.newPod.Spec.NodeName = "node-a" },
			wantOld: 1,
		},
		{
			name: "RWX volume",
			mutate: func(f *fixture) {
				f.pvc.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
			},
			wantOld: 1,
		},
		{
			name: "Recreate strategy",
			mutate: func(f *fixture) {
				f.deploy.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
			},
			wantOld: 1,
		},
		{
			name:    "paused Deployment",
			mutate:  func(f *fixture) { f.deploy.Spec.Paused = true },
			wantOld: 1,
		},
		{
			name:    "pending pod from an old revision",
			mutate:  func(f *fixture) { f.deploy.Annotations[revisionAnnotation] = "3" },
			wantOld: 1,
		},
		{
			name: "holder already terminating",
			mutate: func(f *fixture) {
				f.oldPod.DeletionTimestamp = ptr.To(metav1.NewTime(now))
				f.oldPod.Finalizers = []string{"test"}
			},
			wantRequeue: blockedRecheck,
			wantOld:     1,
		},
		{
			name:    "Deployment not opted in",
			mutate:  func(f *fixture) { f.deploy.Labels = nil },
			wantOld: 1,
		},
		{
			name: "ReplicaSet name matches but owner does not",
			mutate: func(f *fixture) {
				f.newRS.OwnerReferences = []metav1.OwnerReference{ownerRef("Deployment", app, "other-uid")}
			},
			wantOld: 1,
		},
		{
			name: "holder belongs to another Deployment",
			mutate: func(f *fixture) {
				f.oldRS.OwnerReferences = []metav1.OwnerReference{ownerRef("Deployment", "other", "other-uid")}
			},
			wantRequeue: blockedRecheck,
			wantOld:     1,
		},
		{
			name: "backup Job holds the volume",
			mutate: func(f *fixture) {
				job := newPod(f.oldRS, "restic-123-xyz", "node-a", corev1.PodRunning, now.Add(-time.Minute))
				job.OwnerReferences = []metav1.OwnerReference{ownerRef("Job", "restic-123", "job-uid")}
				f.others = append(f.others, job)
			},
			wantRequeue: blockedRecheck,
			wantOld:     1,
		},
		{
			name: "finished backup Job does not block",
			mutate: func(f *fixture) {
				job := newPod(f.oldRS, "restic-123-xyz", "node-a", corev1.PodSucceeded, now.Add(-time.Minute))
				job.OwnerReferences = []metav1.OwnerReference{ownerRef("Job", "restic-123", "job-uid")}
				f.others = append(f.others, job)
			},
			wantOld: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			if tt.mutate != nil {
				tt.mutate(f)
			}
			client := f.client()
			h := f.handoff(client, tt.dryRun)
			h.deployments = f.deploymentLister(t)
			requeue, err := h.Sync(t.Context(), f.newPod)
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if requeue != tt.wantRequeue {
				t.Errorf("requeue = %s, want %s", requeue, tt.wantRequeue)
			}
			if got := oldReplicas(t, client); got != tt.wantOld {
				t.Errorf("old ReplicaSet replicas = %d, want %d", got, tt.wantOld)
			}
		})
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *fixture)
		// change runs after the watcher starts, to check that Deployment events recheck pending pods.
		change  func(t *testing.T, client *fake.Clientset, deploy *appsv1.Deployment)
		wantOld int32
	}{
		{name: "stuck rollout scales down old ReplicaSet", wantOld: 0},
		{name: "Deployment not opted in", mutate: func(f *fixture) { f.deploy.Labels = nil }, wantOld: 1},
		{
			name:   "Deployment opts in later",
			mutate: func(f *fixture) { f.deploy.Labels = nil },
			change: func(t *testing.T, client *fake.Clientset, deploy *appsv1.Deployment) {
				deploy.Labels = map[string]string{"volume-handoff.clevyr.com/enabled": "true"}
				updateDeployment(t, client, deploy)
			},
			wantOld: 0,
		},
		{
			name:   "Deployment unpaused later",
			mutate: func(f *fixture) { f.deploy.Spec.Paused = true },
			change: func(t *testing.T, client *fake.Clientset, deploy *appsv1.Deployment) {
				deploy.Spec.Paused = false
				deploy.Generation++
				updateDeployment(t, client, deploy)
			},
			wantOld: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture()
			if tt.mutate != nil {
				tt.mutate(f)
			}
			client := f.client()
			h := f.handoff(client, false)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error)
			go func() { done <- h.Run(ctx) }()

			if tt.change != nil {
				// Let the watcher sync and pass over the pod once before changing the Deployment.
				waitFor(func() bool { return false }, 200*time.Millisecond)
				if got := oldReplicas(t, client); got != 1 {
					t.Fatalf("old ReplicaSet scaled down before the change: replicas = %d", got)
				}
				tt.change(t, client, f.deploy.DeepCopy())
			}

			// The fake clientset can't signal when the watcher is idle, so poll for the expected state.
			// A negative case waits out the full timeout to give the watcher a chance to do the wrong thing.
			waitFor(func() bool { return tt.wantOld == 0 && oldReplicas(t, client) == 0 }, time.Second)
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := oldReplicas(t, client); got != tt.wantOld {
				t.Errorf("old ReplicaSet replicas = %d, want %d", got, tt.wantOld)
			}
		})
	}
}

func updateDeployment(t *testing.T, client *fake.Clientset, deploy *appsv1.Deployment) {
	t.Helper()
	if _, err := client.AppsV1().Deployments(ns).Update(t.Context(), deploy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func waitFor(cond func() bool, timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
