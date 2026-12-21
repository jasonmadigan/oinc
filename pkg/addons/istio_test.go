package addons

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// what a cluster reports while istiod cannot pull from a retired registry
const (
	retiredPilotImage = "gcr.io/istio-release/pilot:1.29.0"
	pullBackOff       = `Back-off pulling image "gcr.io/istio-release/pilot:1.29.0": ErrImagePull: unable to pull image or OCI artifact: pull image err: initializing source docker://gcr.io/istio-release/pilot:1.29.0: Requesting bearer token: received unexpected HTTP status: 403 Forbidden`
	pullForbidden     = `unable to pull image or OCI artifact: pull image err: initializing source docker://gcr.io/istio-release/pilot:1.29.0: Requesting bearer token: received unexpected HTTP status: 403 Forbidden`
)

var istiodNotReady = []any{
	map[string]any{"type": "Reconciled", "status": "True"},
	map[string]any{"type": "Ready", "status": "False", "reason": "IstiodNotReady", "message": "not all istiod pods are ready"},
	map[string]any{"type": "DependenciesHealthy", "status": "True"},
}

// empty scheme keeps seeded pods unstructured, as in watchdogFakeClient.
func istioFakeClient(objs ...kruntime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		kruntime.NewScheme(),
		map[schema.GroupVersionResource]string{
			istioGVR:     "IstioList",
			podGVR:       "PodList",
			namespaceGVR: "NamespaceList",
		},
		objs...,
	)
}

func istioConfig(objs ...kruntime.Object) *Config {
	return &Config{DynamicClient: istioFakeClient(objs...), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func makeIstio(conditions []any) *unstructured.Unstructured {
	obj := (&istio{}).istioCR()
	if conditions != nil {
		obj.Object["status"] = map[string]any{"conditions": conditions}
	}
	return obj
}

// makeIstiodPod returns an istiod pod whose container waits for the reason
// given, or runs ready when there is none.
func makeIstiodPod(image, reason, message string) *unstructured.Unstructured {
	phase, ready := "Running", "True"
	state := map[string]any{"running": map[string]any{}}
	if reason != "" {
		phase, ready = "Pending", "False"
		state = map[string]any{"waiting": map[string]any{"reason": reason, "message": message}}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      "istiod-5d8f6c7b9-x2x9k",
			"namespace": istioNamespace,
			"labels":    map[string]any{"app": "istiod"},
		},
		"spec": map[string]any{
			"containers": []any{map[string]any{"name": "discovery", "image": image}},
		},
		"status": map[string]any{
			"phase":      phase,
			"conditions": []any{map[string]any{"type": "Ready", "status": ready}},
			"containerStatuses": []any{
				map[string]any{"name": "discovery", "image": image, "state": state},
			},
		},
	}}
}

// makeUnschedulableIstiodPod returns an istiod pod no node has room for.
func makeUnschedulableIstiodPod(image string) *unstructured.Unstructured {
	pod := makeIstiodPod(image, "", "")
	pod.Object["status"] = map[string]any{
		"phase": "Pending",
		"conditions": []any{map[string]any{
			"type": "PodScheduled", "status": "False", "reason": "Unschedulable",
			"message": "0/1 nodes are available: 1 Insufficient memory.",
		}},
	}
	return pod
}

// sail's defaults point at registries istio has retired, so the CR must name
// a live one for the default and for a version selected with istio@VERSION.
func TestIstioCRPullsFromLiveRegistry(t *testing.T) {
	for version, want := range map[string]string{"": "v1.29.0", "1.28.0": "v1.28.0"} {
		t.Run("version="+version, func(t *testing.T) {
			cr := (&istio{version: version}).istioCR()
			if got, _, _ := unstructured.NestedString(cr.Object, "spec", "version"); got != want {
				t.Errorf("spec.version = %q, want %q", got, want)
			}
			if got, _, _ := unstructured.NestedString(cr.Object, "spec", "namespace"); got != "istio-system" {
				t.Errorf("spec.namespace = %q, want istio-system", got)
			}
			if got, _, _ := unstructured.NestedString(cr.Object, "spec", "values", "global", "hub"); got != "docker.io/istio" {
				t.Errorf("spec.values.global.hub = %q, want docker.io/istio", got)
			}
		})
	}
}

func TestIstioReadyState(t *testing.T) {
	tests := []struct {
		name       string
		conditions []any
		wantReady  bool
		wantWhy    []string
	}{
		{"empty status", nil, false, []string{"status empty"}},
		{"ready", readyTrue, true, nil},
		{"istiod not ready", istiodNotReady, false, []string{"Ready=False", "IstiodNotReady", "not all istiod pods are ready"}},
		{
			"failed reconcile",
			[]any{
				map[string]any{"type": "Reconciled", "status": "False", "reason": "ReconcileError", "message": "failed to install chart"},
				map[string]any{"type": "Ready", "status": "False", "reason": "IstiodNotReady", "message": "istiod Deployment not found"},
			},
			false,
			[]string{"Reconciled=False", "failed to install chart", "istiod Deployment not found"},
		},
		{
			"no ready condition",
			[]any{map[string]any{"type": "Reconciled", "status": "True"}},
			false,
			[]string{"no Ready condition"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready, why := istioReadyState(makeIstio(tt.conditions))
			if ready != tt.wantReady {
				t.Errorf("ready = %v, want %v", ready, tt.wantReady)
			}
			for _, want := range tt.wantWhy {
				if !strings.Contains(why, want) {
					t.Errorf("why = %q, want it to contain %q", why, want)
				}
			}
			if strings.Contains(why, "DependenciesHealthy") {
				t.Errorf("why = %q, must not list conditions that are met", why)
			}
		})
	}
}

func TestWaitForIstioReady(t *testing.T) {
	ctx := context.Background()

	t.Run("ready", func(t *testing.T) {
		cfg := istioConfig(makeIstio(readyTrue))
		if err := waitForIstioReady(ctx, cfg, time.Second, time.Millisecond); err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})

	t.Run("waits until istiod is ready", func(t *testing.T) {
		cfg := istioConfig(makeIstio(istiodNotReady))
		polls := 0
		cfg.DynamicClient.(*dynamicfake.FakeDynamicClient).PrependReactor("get", "istios", func(k8stesting.Action) (bool, kruntime.Object, error) {
			if polls++; polls > 3 {
				return true, makeIstio(readyTrue), nil
			}
			return false, nil, nil
		})
		if err := waitForIstioReady(ctx, cfg, time.Second, time.Millisecond); err != nil {
			t.Fatalf("want nil once ready, got %v", err)
		}
		if polls <= 3 {
			t.Errorf("returned after %d polls, before the CR was ready", polls)
		}
	})

	t.Run("names a failed image pull", func(t *testing.T) {
		cfg := istioConfig(makeIstio(istiodNotReady), makeIstiodPod(retiredPilotImage, "ImagePullBackOff", pullBackOff))
		err := waitForIstioReady(ctx, cfg, 20*time.Millisecond, time.Millisecond)
		if err == nil {
			t.Fatal("want timeout while istiod cannot pull its image")
		}
		for _, want := range []string{
			"istio/default not ready after 20ms",
			"IstiodNotReady",
			"istio-system/istiod-5d8f6c7b9-x2x9k",
			"container discovery",
			"image " + retiredPilotImage,
			"ImagePullBackOff",
			"403 Forbidden",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should contain %q", err, want)
			}
		}
	})

	t.Run("reports only pods that are not ready", func(t *testing.T) {
		stuck := makeIstiodPod("docker.io/istio/pilot:1.29.0", "ContainerCreating", "")
		ready := makeIstiodPod("docker.io/istio/pilot:1.29.0", "", "")
		ready.SetName("istiod-5d8f6c7b9-ready")
		other := makeIstiodPod("example.com/other:1", "CrashLoopBackOff", "back-off restarting")
		other.SetName("unrelated")
		other.SetLabels(map[string]string{"app": "something-else"})
		cfg := istioConfig(makeIstio(istiodNotReady), stuck, ready, other)

		err := waitForIstioReady(ctx, cfg, 20*time.Millisecond, time.Millisecond)
		if err == nil {
			t.Fatal("want timeout")
		}
		if want := "container discovery (image docker.io/istio/pilot:1.29.0) waiting: ContainerCreating"; !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
		if strings.HasSuffix(err.Error(), ": ") {
			t.Errorf("error %q must not end with an empty message", err)
		}
		for _, unwanted := range []string{"istiod-5d8f6c7b9-ready", "unrelated", "CrashLoopBackOff"} {
			if strings.Contains(err.Error(), unwanted) {
				t.Errorf("error %q must not mention %q", err, unwanted)
			}
		}
	})

	t.Run("unschedulable pod", func(t *testing.T) {
		cfg := istioConfig(makeIstio(istiodNotReady), makeUnschedulableIstiodPod("docker.io/istio/pilot:1.29.0"))
		err := waitForIstioReady(ctx, cfg, 20*time.Millisecond, time.Millisecond)
		if err == nil {
			t.Fatal("want timeout")
		}
		for _, want := range []string{"is Pending", "PodScheduled=False", "Insufficient memory"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should contain %q", err, want)
			}
		}
	})

	t.Run("failed reconcile leaves no pods", func(t *testing.T) {
		cfg := istioConfig(makeIstio([]any{
			map[string]any{"type": "Reconciled", "status": "False", "reason": "ReconcileError", "message": "failed to install chart"},
			map[string]any{"type": "Ready", "status": "False", "reason": "IstiodNotReady", "message": "istiod Deployment not found"},
		}))
		err := waitForIstioReady(ctx, cfg, 20*time.Millisecond, time.Millisecond)
		if err == nil {
			t.Fatal("want timeout")
		}
		for _, want := range []string{"ReconcileError", "failed to install chart", "no istiod pods in istio-system"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should contain %q", err, want)
			}
		}
	})

	t.Run("missing CR", func(t *testing.T) {
		err := waitForIstioReady(ctx, istioConfig(), 20*time.Millisecond, time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "cannot get istio") {
			t.Fatalf("want an error naming the missing CR, got %v", err)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		err := waitForIstioReady(cctx, istioConfig(makeIstio(nil)), time.Second, time.Millisecond)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	})
}

// a CR from an earlier oinc has no hub, so istiod cannot pull from sail's
// retired default. recreating the CR fixes that and nothing else, and with
// mcp-gateway installed only a new cluster recovers in time.
func TestIstioRecreateHint(t *testing.T) {
	const (
		deleteCR        = "istio/default sets no values.global.hub and uses sail's default registry: delete it and re-run so oinc can recreate it with docker.io/istio"
		recreateCluster = "istio/default sets no values.global.hub and uses sail's default registry: recreate the cluster (oinc delete, then oinc create with this oinc), as mcp-gateway's extension controller does not recover promptly by itself"
		livePilotImage  = "docker.io/istio/pilot:1.29.0"
		livePullBackOff = `Back-off pulling image "docker.io/istio/pilot:1.29.0"`
	)
	tests := []struct {
		name       string
		hub        bool
		mcpGateway bool
		pod        *unstructured.Unstructured
		want       string
	}{
		{"no hub, image pull back-off", false, false, makeIstiodPod(retiredPilotImage, "ImagePullBackOff", pullBackOff), deleteCR},
		{"no hub, failed image pull", false, false, makeIstiodPod(retiredPilotImage, "ErrImagePull", pullForbidden), deleteCR},
		{"no hub, image pull back-off, mcp-gateway", false, true, makeIstiodPod(retiredPilotImage, "ImagePullBackOff", pullBackOff), recreateCluster},
		{"no hub, failed image pull, mcp-gateway", false, true, makeIstiodPod(retiredPilotImage, "ErrImagePull", pullForbidden), recreateCluster},
		{"no hub, unschedulable", false, false, makeUnschedulableIstiodPod(retiredPilotImage), ""},
		{"no hub, unschedulable, mcp-gateway", false, true, makeUnschedulableIstiodPod(retiredPilotImage), ""},
		{"no hub, container creating", false, false, makeIstiodPod(retiredPilotImage, "ContainerCreating", ""), ""},
		{"oinc's hub, image pull back-off", true, false, makeIstiodPod(livePilotImage, "ImagePullBackOff", livePullBackOff), ""},
		{"oinc's hub, image pull back-off, mcp-gateway", true, true, makeIstiodPod(livePilotImage, "ImagePullBackOff", livePullBackOff), ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := makeIstio(istiodNotReady)
			if !tt.hub {
				unstructured.RemoveNestedField(cr.Object, "spec", "values")
			}
			objs := []kruntime.Object{cr, tt.pod}
			if tt.mcpGateway {
				objs = append(objs, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "v1",
					"kind":       "Namespace",
					"metadata":   map[string]any{"name": mcpGatewayNamespace},
				}})
			}
			err := waitForIstioReady(context.Background(), istioConfig(objs...), 20*time.Millisecond, time.Millisecond)
			if err == nil {
				t.Fatal("want timeout")
			}
			for _, hint := range []string{deleteCR, recreateCluster} {
				if got, want := strings.Contains(err.Error(), hint), hint == tt.want; got != want {
					t.Errorf("hint %q shown = %v, want %v, in %q", hint, got, want, err)
				}
			}
		})
	}
}

// the addon used to report ready as soon as the CR existed, so a control
// plane that never started surfaced as a failure in a later addon.
func TestIstioControlPlaneWaitsForTheCR(t *testing.T) {
	ctx := context.Background()

	t.Run("not ready until the CR is", func(t *testing.T) {
		cfg := istioConfig()
		err := (&istio{}).ensureControlPlane(ctx, cfg, 20*time.Millisecond, time.Millisecond)
		if err == nil {
			t.Fatal("ready with an Istio CR that has no status")
		}
		if !strings.Contains(err.Error(), "istio/default not ready") {
			t.Errorf("error %q should name the Istio CR", err)
		}
		cr, err := cfg.DynamicClient.Resource(istioGVR).Get(ctx, "default", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Istio CR was not created: %v", err)
		}
		if hub, _, _ := unstructured.NestedString(cr.Object, "spec", "values", "global", "hub"); hub != "docker.io/istio" {
			t.Errorf("created CR hub = %q, want docker.io/istio", hub)
		}
	})

	t.Run("ready once sail reports it", func(t *testing.T) {
		cfg := istioConfig()
		client := cfg.DynamicClient.(*dynamicfake.FakeDynamicClient)
		client.PrependReactor("create", "istios", func(action k8stesting.Action) (bool, kruntime.Object, error) {
			cr := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured)
			if err := unstructured.SetNestedSlice(cr.Object, readyTrue, "status", "conditions"); err != nil {
				t.Fatal(err)
			}
			return false, nil, nil
		})
		if err := (&istio{}).ensureControlPlane(ctx, cfg, time.Second, time.Millisecond); err != nil {
			t.Fatalf("want nil, got %v", err)
		}

		client.ClearActions()
		if err := (&istio{}).ensureControlPlane(ctx, cfg, time.Second, time.Millisecond); err != nil {
			t.Fatalf("reinstall: %v", err)
		}
		for _, action := range client.Actions() {
			if action.GetVerb() != "get" {
				t.Errorf("reinstall changed an existing resource: %v", action)
			}
		}
	})
}
