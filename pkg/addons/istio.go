package addons

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	defaultSailVersion  = "1.29.0"
	defaultIstioVersion = "v1.29.0"
	// where istio publishes its images. sail up to 1.30 defaults to
	// registries istio has retired
	istioHub       = "docker.io/istio"
	istioNamespace = "istio-system"
	istioName      = "default"
)

var istioGVR = schema.GroupVersionResource{
	Group: "sailoperator.io", Version: "v1", Resource: "istios",
}

func init() { Register(&istio{}) }

type istio struct {
	version string
}

func (i *istio) Name() string           { return "istio" }
func (i *istio) Dependencies() []string { return nil }

func (i *istio) SetOptions(opts map[string]string) {
	if v, ok := opts["version"]; ok {
		i.version = v
	}
}

func (i *istio) resolveSailVersion() string {
	if i.version != "" {
		return i.version
	}
	return defaultSailVersion
}

func (i *istio) Install(ctx context.Context, cfg *Config) error {
	if _, err := exec.LookPath("helm"); err != nil {
		return fmt.Errorf("istio addon requires helm: %w", err)
	}

	v := i.resolveSailVersion()
	chartURL := fmt.Sprintf("https://github.com/istio-ecosystem/sail-operator/releases/download/%s/sail-operator-%s.tgz", v, v)
	cfg.Logger.Info("installing sail operator via helm", "version", v)

	dir, chart, err := pullChart(ctx, cfg, chartURL)
	if err != nil {
		return fmt.Errorf("pulling sail-operator chart: %w", err)
	}
	defer os.RemoveAll(dir)

	out, err := exec.CommandContext(ctx, "helm", "upgrade", "--install",
		"sail-operator", chart,
		"--create-namespace",
		"-n", "sail-operator",
		"--wait",
		"--timeout", "5m",
	).CombinedOutput()
	if err != nil {
		return fmt.Errorf("helm install sail-operator: %s: %w", string(out), err)
	}

	cfg.Logger.Info("sail operator installed")
	return nil
}

func (i *istio) Ready(ctx context.Context, cfg *Config) error {
	if err := waitForDeployment(ctx, cfg, "sail-operator", "sail-operator", 5*time.Minute); err != nil {
		return err
	}
	return i.ensureControlPlane(ctx, cfg, 5*time.Minute, 5*time.Second)
}

// ensureControlPlane creates the Istio CR and waits for it, so a control
// plane that cannot start fails here and not in a later addon.
func (i *istio) ensureControlPlane(ctx context.Context, cfg *Config, timeout, interval time.Duration) error {
	if err := ensureNamespace(ctx, cfg, istioNamespace); err != nil {
		return err
	}
	if err := ensureResource(ctx, cfg, istioGVR, i.istioCR()); err != nil {
		return err
	}
	return waitForIstioReady(ctx, cfg, timeout, interval)
}

// istioCR builds the Istio CR. global.hub is the registry of every image the
// CR deploys (istiod, gateway and sidecar proxies); tags stay the chart's.
func (i *istio) istioCR() *unstructured.Unstructured {
	// use the istio version that matches the sail operator version
	istioVersion := defaultIstioVersion
	if i.version != "" {
		istioVersion = "v" + i.version
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "sailoperator.io/v1",
			"kind":       "Istio",
			"metadata": map[string]any{
				"name": istioName,
			},
			"spec": map[string]any{
				"namespace": istioNamespace,
				"version":   istioVersion,
				"values": map[string]any{
					"global": map[string]any{
						"hub": istioHub,
					},
				},
			},
		},
	}
}

// waitForIstioReady polls until the Istio CR reports Ready=True. sail only
// says that istiod is not ready, so a timeout adds what its pods wait on.
func waitForIstioReady(ctx context.Context, cfg *Config, timeout, interval time.Duration) error {
	cfg.Logger.Info("waiting for istio control plane", "istio", istioName, "namespace", istioNamespace)
	deadline := time.Now().Add(timeout)
	why := "not yet observed"
	var last *unstructured.Unstructured

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		obj, err := cfg.DynamicClient.Resource(istioGVR).Get(ctx, istioName, metav1.GetOptions{})
		if err != nil {
			why = fmt.Sprintf("cannot get istio: %v", err)
		} else {
			last = obj
			var ready bool
			ready, why = istioReadyState(obj)
			if ready {
				cfg.Logger.Info("istio control plane ready", "istio", istioName)
				return nil
			}
		}
		cfg.Logger.Debug("waiting for istio control plane", "why", why)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	state, pullFailed := istiodPodsState(ctx, cfg)
	return fmt.Errorf("istio/%s not ready after %s (%s); %s%s", istioName, timeout, why, state, recreateHint(ctx, cfg, last, pullFailed))
}

// recreateHint is the way out for a CR that an earlier oinc created without
// a hub, which ensureResource leaves as it is, when istiod cannot pull from
// sail's default registry. recreating the CR fixes no other failure. with
// mcp-gateway installed only a new cluster recovers in time: its extension's
// controller backs off while istiod is down.
func recreateHint(ctx context.Context, cfg *Config, cr *unstructured.Unstructured, pullFailed bool) string {
	if cr == nil || !pullFailed {
		return ""
	}
	if hub, _, _ := unstructured.NestedString(cr.Object, "spec", "values", "global", "hub"); hub != "" {
		return ""
	}
	if mcpGatewayInstalled(ctx, cfg) {
		return fmt.Sprintf("; istio/%s sets no values.global.hub and uses sail's default registry: recreate the cluster (oinc delete, then oinc create with this oinc), as mcp-gateway's extension controller does not recover promptly by itself", istioName)
	}
	return fmt.Sprintf("; istio/%s sets no values.global.hub and uses sail's default registry: delete it and re-run so oinc can recreate it with %s", istioName, istioHub)
}

// istioReadyState reports whether the CR's Ready condition is True, plus
// every condition that is not: a failed reconcile shows under Reconciled.
func istioReadyState(obj *unstructured.Unstructured) (bool, string) {
	conditions, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !found || len(conditions) == 0 {
		return false, "status empty"
	}
	var unmet []string
	hasReady := false
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if cm["type"] == "Ready" {
			if cm["status"] == "True" {
				return true, ""
			}
			hasReady = true
		}
		if cm["status"] != "True" {
			unmet = append(unmet, fmt.Sprintf("%v=%v reason=%v message=%v", cm["type"], cm["status"], cm["reason"], cm["message"]))
		}
	}
	if !hasReady {
		unmet = append(unmet, "no Ready condition")
	}
	return false, strings.Join(unmet, ", ")
}

// istiodPodsState says what keeps the istiod pods from being ready, and
// whether one of them waits on an image it could not pull.
func istiodPodsState(ctx context.Context, cfg *Config) (string, bool) {
	pods, err := cfg.DynamicClient.Resource(podGVR).Namespace(istioNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=istiod"})
	if err != nil {
		return fmt.Sprintf("cannot list istiod pods: %v", err), false
	}
	if len(pods.Items) == 0 {
		return fmt.Sprintf("no istiod pods in %s", istioNamespace), false
	}
	var states []string
	pullFailed := false
	for n := range pods.Items {
		pod := &pods.Items[n]
		if !podRunningReady(pod) {
			states = append(states, podNotReadyState(pod))
			pullFailed = pullFailed || imagePullFailed(pod)
		}
	}
	if len(states) == 0 {
		return "istiod pods are ready", false
	}
	return strings.Join(states, "; "), pullFailed
}

// imagePullFailed reports whether a container of the pod waits on an image
// the kubelet could not pull.
func imagePullFailed(pod *unstructured.Unstructured) bool {
	statuses, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
	for _, s := range statuses {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		reason, _, _ := unstructured.NestedString(sm, "state", "waiting", "reason")
		if reason == "ErrImagePull" || reason == "ImagePullBackOff" {
			return true
		}
	}
	return false
}

// podNotReadyState names each waiting container with its image and the
// kubelet's reason, which is where a failed image pull shows. a pod with none
// waiting gets its phase and unmet conditions.
func podNotReadyState(pod *unstructured.Unstructured) string {
	name := pod.GetNamespace() + "/" + pod.GetName()

	var waiting []string
	statuses, _, _ := unstructured.NestedSlice(pod.Object, "status", "containerStatuses")
	for _, s := range statuses {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		state, found, _ := unstructured.NestedMap(sm, "state", "waiting")
		if !found {
			continue
		}
		detail := fmt.Sprintf("container %v (image %v) waiting: %v", sm["name"], sm["image"], state["reason"])
		if message, _ := state["message"].(string); message != "" {
			detail += ": " + message
		}
		waiting = append(waiting, detail)
	}
	if len(waiting) > 0 {
		return fmt.Sprintf("pod %s %s", name, strings.Join(waiting, ", "))
	}

	phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
	detail := fmt.Sprintf("pod %s is %s", name, phase)
	conditions, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
	for _, c := range conditions {
		cm, ok := c.(map[string]any)
		if !ok || cm["status"] == "True" {
			continue
		}
		detail += fmt.Sprintf(", %v=%v", cm["type"], cm["status"])
		if message, _ := cm["message"].(string); message != "" {
			detail += ": " + message
		}
	}
	return detail
}
