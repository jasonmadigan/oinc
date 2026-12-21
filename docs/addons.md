# Addons

## Overview

The base oinc cluster includes MicroShift + OLM + Console + ConsolePlugin CRD + the `monitoring.coreos.com` CRDs ([monitoring APIs](architecture.md#monitoring-apis)). Addons layer extra infrastructure on top for specific use cases.

## Available addons

| Addon | Default version | Install method | Dependencies |
|-|-|-|-|
| `gateway-api` | 1.4.1 | upstream CRD manifests | none (istio, metallb with `--gateway-api-gateway`) |
| `cert-manager` | 1.17.1 | upstream manifests | none |
| `metallb` | 0.14.9 | upstream manifests | none |
| `istio` | 1.29.0 (sail) | helm (sail operator) | none |
| `kuadrant` | 1.4.1 | helm | gateway-api, cert-manager, metallb, istio |
| `rhcl` | head of `stable` | OLM (Red Hat operator index) | gateway-api, cert-manager, metallb, istio |
| `rhdh` | 6.2.2 (chart) | helm | none |
| `mcp-gateway` | 0.8.0 | helm (OCI) | kuadrant |

## Install methods

### Upstream manifests (gateway-api, cert-manager, metallb)

Downloaded via curl and applied via `kubectl apply --server-side --force-conflicts`. Curl is used instead of Go's `net/http` because Go's network stack breaks inside privileged containers on macOS. See [download retries](#download-retries).

For gateway-api specifically, CRDs are applied via the dynamic k8s client directly (not kubectl) since it only needs to handle CRD resources.

Gateway API 1.4.1 is the default because it matches MCP Gateway and includes the HTTPRoute rule-name schema that its controller-generated routes use. A fresh addon install downloads the `v1.4.1` standard manifest. Another Gateway API generation can still be selected with the normal addon version syntax, for example `gateway-api@1.2.1`.

### Upgrading Gateway API on an existing cluster

The gateway-api install path upgrades existing CRDs: it fetches the selected standard manifest and updates each CRD in place using its current Kubernetes `resourceVersion`. The non-interactive CLI path always runs that install logic, so this command forces stdout to be non-interactive while leaving progress and errors visible on stderr:

```bash
oinc addon install gateway-api >/dev/null
```

After the command succeeds, the existing Gateway API CRDs have been updated to the current default (`v1.4.1`). There is one CLI distinction to be aware of: with stdout attached to a terminal, `oinc addon install` uses the interactive step planner, which skips addons already reported ready. In that mode, a plain rerun can print `All requested addons are already installed` without reapplying the CRDs; use the non-interactive invocation above when updating an existing ready installation.

Updating the CRDs does not guarantee recovery of MCP resources that were already reconciled while the `v1.2.1` structural schema was pruning HTTPRoute rule names. In the affected environment used to verify this upgrade, the MCP Gateway controller restored the names on its managed HTTPRoute, but the existing `MCPServerRegistration` remained `Ready=False` and the gateway continued to report zero servers. Annotating or recreating the registration, restarting the controller, and recreating the `MCPGatewayExtension` did not repair that stale environment.

There is therefore no verified surgical recovery for an MCP environment created with the old CRDs. For a working MCP Gateway, upgrade the oinc binary first, then recreate the disposable oinc cluster with the same addon and instance options and reapply the MCP example resources. Back up anything that must survive before running `oinc delete --force`; a newly created cluster installs `v1.4.1` before MCP Gateway reconciles its resources.

### Helm (istio, kuadrant, rhdh, mcp-gateway)

Uses `helm upgrade --install` for idempotency. Helm must be available in `$PATH`.

Charts are downloaded first with `helm pull` into a temporary directory, then installed from the local archive, so a failed download can be retried (see [download retries](#download-retries)). Charts are located with `--repo`, so oinc does not add repositories to your Helm configuration.

- **Istio**: installs the Sail operator from a GitHub release tarball, then in the `Ready` phase creates an `Istio` CR and waits for it to become ready. The CR takes its images from `docker.io/istio` (`spec.values.global.hub`), as Sail releases up to 1.30 default to registries Istio has retired. A timeout names what the istiod pods are waiting on, such as a failed image pull. An existing CR is left as it is: a cluster created by an earlier oinc keeps Sail's registry until it is recreated, or `istio/default` is deleted and the addon installed again. With mcp-gateway installed, recreate the cluster: its extension does not recover promptly when only `istio/default` is recreated.
- **Kuadrant**: installs the operator chart from `https://kuadrant.io/helm-charts/`, then creates a `Kuadrant` CR and waits for it to become ready
- **RHDH**: installs the `backstage` chart from the RHDH chart repository into the `rhdh` namespace (see below)
- **MCP Gateway**: uses the OCI chart at `oci://ghcr.io/kuadrant/charts/mcp-gateway` for the instance in `mcp-gateway-system`; reuses Kuadrant's bundled controller and CRDs when available, otherwise installs the full chart. Creates a Gateway and ReferenceGrant in `gateway-system` as prerequisites.

### Download retries

Release hosts and registries fail for tens of seconds at a time with 5xx, 429 or reset connections. Every download oinc makes (addon manifests, Helm charts, and the ConsolePlugin and monitoring CRDs) is retried three times, 2, 5 and 10 seconds apart, and each retry is logged with its cause. Curl runs with `--fail`, so an error page is never applied as a manifest. When the retries are spent, oinc fails with the last error.

## MCP Gateway

Recent Kuadrant operator builds (including `kuadrant@latest` after [Kuadrant/kuadrant-operator#2202](https://github.com/Kuadrant/kuadrant-operator/pull/2202)) deploy the MCP Gateway controller in `kuadrant-system` and manage its CRDs. They do not create a Gateway or `MCPGatewayExtension` instance. Request both addons to configure one:

```bash
oinc create --addons kuadrant@latest,mcp-gateway --metallb-address-pool auto
```

The MCP addon checks the `MCPGatewayExtension` CRD's `app.kubernetes.io/managed-by` label. When Kuadrant owns it, oinc renders the chart with `controller.enabled=false` and applies only instance resources using server-side apply, without forcing ownership conflicts. It uses the API version served by the installed CRD: published charts can still render `v1alpha1` while the bundled controller serves `v1`. No standalone MCP Helm release, controller, RBAC, or CRDs are installed in this mode.

oinc downloads the selected chart to a temporary directory before rendering the local archive. This keeps OCI registry progress messages out of the manifests, including with Helm 4.2.4, which prints them to stdout. The temporary files are removed when installation finishes or fails. Invalid manifests and unexpected controller resources still stop installation before any instance resources are applied.

The `mcp-gateway@VERSION` option selects the chart used to render the instance, and `--mcp-gateway-values FILE` supplies its values overlay. Kuadrant controls the controller and broker images; chart image and controller settings do not override them. oinc forces `controller.enabled=false` after the overlay and keeps the instance's gateway port at 80. Values rendered into instance resources, such as the public host, backend ping interval and extension fields, still apply. Values used only by the controller deployment are ignored. Readiness checks the controller, the Gateway's `Programmed=True` condition and assigned address, and its accepted `mcp` listener. A timeout includes the last programming condition reason and message, such as `AddressNotAssigned`. Status requires an extension instance as well as the controller.

Before creating `gateway-system/mcp-gateway`, oinc creates the `mcp-gateway-params` ConfigMap and references it through `spec.infrastructure.parametersRef`. Its Service overlay sets `spec.loadBalancerClass: oinc.io/metallb` before Istio creates the Service. This applies to both managed and standalone installations. An address pool is required; use `--metallb-address-pool auto` or supply a pool yourself. Existing Gateways without infrastructure parameters stop installation with a recreate hint; see [migration from v0.4.3](#migration-from-v043).

Older Kuadrant releases without bundled MCP support retain the standalone Helm installation, using chart 0.8.0 by default. A failed ownership lookup stops installation rather than attempting a second controller install.

For an existing cluster whose MCP install failed with `conflict with "kuadrant-operator": .spec.versions`, rebuild or update oinc and run:

```bash
oinc addon install kuadrant@latest,mcp-gateway --metallb-address-pool auto
```

The interactive installer skips ready dependencies and configures the missing MCP instance. This does not migrate or uninstall an existing standalone MCP Helm release.

## RHDH

Installs Red Hat Developer Hub with guest auth enabled, exposed via an OpenShift Route on the HTTP port oinc already maps. With default ports the app is reachable at `http://rhdh.127.0.0.1.nip.io:9080` (guest sign-in, no port-forward needed).

The version syntax pins the chart from https://redhat-developer.github.io/rhdh-chart/: `rhdh@6.2.2` installs chart 6.2.2 (which the addon pairs with the `rhdh:1.10` image line, since the chart's own default image is the `next` nightly), `rhdh@latest` follows the chart index. The chart carries no appVersion and is image-agnostic.

### Options

Configured via flags on `oinc create` and `oinc addon install`:

| Flag | Effect |
|-|-|
| `--rhdh-image repo:tag` | custom RHDH image. Rendered with `registry: ""` so `localhost/` refs sideloaded via `oinc load-image` resolve, and `pullPolicy: IfNotPresent` |
| `--rhdh-values file` | helm values overlay merged into the chart install, for dynamic-plugins config and app-config extras |
| `--rhdh-disable-quickstart` | disables the quickstart onboarding plugin (its persistent progressbar breaks e2e page-ready waits) |

The overlay is passed to helm after the addon's base values, so it wins on conflicts. Helm merges maps per-key but replaces lists wholesale: an overlay that sets `global.dynamic.plugins` owns the whole list, including the quickstart entry added by `--rhdh-disable-quickstart`, and one that sets `upstream.backstage.extraVolumes` must re-declare the full volume set described below.

### MicroShift quirks the addon owns

- The chart defaults `dynamic-plugins-root` to an ephemeral 5Gi PVC; OINC's base image installs no storage provisioner, so it is overridden to an `emptyDir`. Because helm replaces the `extraVolumes` list wholesale, the addon re-declares the full seven-volume set the `install-dynamic-plugins` initContainer and main container mount (`dynamic-plugins-root`, `dynamic-plugins`, `dynamic-plugins-npmrc`, `dynamic-plugins-registry-auth`, `npmcacache`, `extensions-catalog`, `temp`); dropping any of them gets the Deployment rejected with orphan volumeMounts.
- Postgres persistence is off (emptyDir) with a 2Gi ephemeral-storage limit; the chart default limit of 20Mi assumes a PVC and would evict the pod.
- The Route is created with TLS disabled and an explicit host on the cluster ingress hostname, and the app's `baseUrl`/CORS origin are set to the externally mapped URL (RHDH bakes its external URL into app config).

## RHCL

The `rhcl` addon installs Red Hat Connectivity Link, the downstream build of Kuadrant, through OLM from a Red Hat operator index. It is an alternative to `kuadrant`: same dependencies, same `kuadrant-system` namespace and operator deployment, so the two cannot be combined, in one request or on one cluster. `mcp-gateway` requires `kuadrant`, so it cannot be combined with `rhcl` either.

RHCL versions are not Kuadrant versions: RHCL 1.4 is built from kuadrant-operator `release-1.5`.

```bash
oinc pull-secret set ~/Downloads/pull-secret.json
oinc create --version ocp-4.23 --addons rhcl@1.4.3
```

### Versions and channels

| Spec | Installs | Channel |
|-|-|-|
| `rhcl@x.y.z` | `rhcl-operator.vx.y.z` | `stable-x.y`, or `stable` for versions published before minor channels (up to 1.4.2) |
| `rhcl` | head of `stable` | `stable` |

`stable` ends at 1.4.3. Later versions ship only on their minor channel, so pin them: `rhcl@1.5.0`.

Pre-flight looks the version up in the Red Hat catalog API (`catalog.redhat.com/api/containers/v1/operators/bundles`), and the install uses the newest `redhat-operator-index` that carries it on that channel. The index need not match the cluster: 1.4.3 on a 4.23 cluster installs from the v4.22 index.

`--rhcl-index <image>` installs from that index and skips the lookup, for when the API is unreachable or the index is not one it describes. Without the catalog, `rhcl@x.y.z` maps to `stable-x.y` and bare `rhcl` follows the head of `stable`. A version that index lacks fails once its catalog is up, with OLM's reason.

### Install plans

The Subscription pins `startingCSV` with manual approval, and oinc approves only the InstallPlan that carries the requested CSV. The bundle pins its dependencies exactly (1.4.3: authorino-operator 1.4.3, limitador-operator 1.4.2, dns-operator 1.4.2), so that plan is deterministic. Plans for later versions are left unapproved: after `rhcl@1.4.3`, the 1.4.4 plan stays in `RequiresApproval`.

oinc does not change an installed version. Asking for another one fails in pre-flight: recreate the cluster, or approve the pending plan yourself.

### Pull secret

RHCL images come from `registry.redhat.io`, so the stored pull secret needs credentials for it and the cluster needs it mounted at `/etc/crio/openshift-pull-secret`:

- `ocp-4.23` always mounts it.
- OKD versions mount it, read-only, only when `rhcl` is in `--addons` at create time. Their CRI-O reads the same path. Other OKD clusters still get no Red Hat credentials.

`oinc addon install rhcl` on a cluster created without the mount fails in pre-flight. Recreate it with `rhcl` in `--addons`.

### Console plugin

`--rhcl-console-plugin` has the operator deploy its console plugin and loads it into the Console.

The operator deploys the plugin only where a `ClusterVersion` is served, which MicroShift lacks. The addon therefore applies the `ClusterVersion` and `ClusterOperator` CRDs from `openshift/api` and creates a `ClusterVersion` named `version` that reports the cluster's OpenShift minor (`4.22.0` on OKD 4.22), from which the operator picks the plugin build. It does so before the operator first starts. Where RHCL is already running it restarts the operator once, as the operator only looks when it starts. `ClusterOperator` is there for OLM, which reports to it as soon as the `config.openshift.io` group is served and logs errors if it cannot.

oinc's Console runs outside the cluster, so it reaches the plugin the way `oinc console sync-plugin-proxy` reaches plugin backends: a shadow LoadBalancer Service for the plugin's Service, a NetworkPolicy admitting traffic to those pods from outside the cluster (the operator admits only the in-cluster Console), the service CA and a host entry. The Console is restarted with the plugin's assets and proxies added to the settings it already had. The host entry holds the cluster container's address: if that changes, run the install again to refresh it.

### Options

| Flag | Effect |
|-|-|
| `--rhcl-index IMAGE` | operator index to install from, skipping the catalog lookup |
| `--rhcl-console-plugin` | have the operator deploy its console plugin, by giving the cluster a `ClusterVersion`, and load it into the Console |
| `--kuadrant-devportal` | as for `kuadrant`, see [instance options](#instance-options) |

## Instance options

By default the kuadrant, rhcl, metallb and gateway-api addons install operators and CRDs but no instances beyond a bare `Kuadrant` CR. Opt-in flags (on `oinc create` and `oinc addon install`) make oinc create the instances a working cluster needs:

| Flag | Effect |
|-|-|
| `--kuadrant-devportal` | with `kuadrant` or `rhcl`: sets `spec.components.developerPortal.enabled: true` on the `Kuadrant` CR (created with it, or merge-patched onto an existing CR), then waits for `deployment/developer-portal-controller` in `kuadrant-system` to be Available |
| `--metallb-address-pool VALUE` | creates an `IPAddressPool` (`oinc-pool`) and `L2Advertisement` (`oinc-l2`) in `metallb-system` once the controller is up. `auto` derives an `x.y.z.200-x.y.z.220` range from the cluster container's network subnet; an explicit range (`start-end`) or CIDR is used as given, validated at pre-flight |
| `--gateway-api-gateway` | creates a `Gateway` named `kuadrant-ingressgateway` (istio class, http/80, routes from all namespaces) in `gateway-system` and waits for it to be Programmed with an address |

All three together give a cluster where the developer portal runs and the gateway has a real address:

```bash
oinc create --addons kuadrant@latest \
  --kuadrant-devportal --metallb-address-pool auto --gateway-api-gateway
```

Defaults are unchanged: without the flags the addons behave exactly as before.

Mechanics worth knowing:

- **Portal field verification**: structural CRD pruning silently drops unknown fields, so a write can report success without taking effect. The addon re-reads the CR after writing and fails loud if `spec.components.developerPortal` did not persist, which means the installed kuadrant version predates the field; pin one that ships it (e.g. `kuadrant@latest`).
- **Gateway address via the scoped metallb**: oinc's metallb only manages services with `spec.loadBalancerClass: oinc.io/metallb` (see below), and istio's auto-deployed gateway service would be class-less. The field is immutable after creation, so the addon creates a ConfigMap (`kuadrant-ingressgateway-params`) referenced from the Gateway's `spec.infrastructure.parametersRef`; istio's gateway deployment controller strategic-merges its `service` overlay into the rendered Service before first apply, so the Service is born with the class and the scoped metallb assigns it an address. The metallb scoping itself is untouched.
- **Ordering**: `--gateway-api-gateway` gives the gateway-api addon dependencies on istio and metallb, so the Gateway is only created and waited on once istiod can deploy it and metallb can address it. Pair it with `--metallb-address-pool` (or a pre-existing pool), otherwise the Programmed wait times out.
- **Idempotence**: pools and Gateways are created if absent. Enabling the developer portal can patch an existing Kuadrant CR; re-running installation also performs readiness checks. The interactive planner can skip already-ready addons, as described above.

### Consumer-created Istio Gateways

`--metallb-address-pool auto` creates the pool. The MetalLB addon installs `istio-system/oinc-gateway-defaults`, labelled `gateway.istio.io/defaults-for-class: istio`. Istio uses its Service overlay to set `spec.loadBalancerClass: oinc.io/metallb` for consumer Gateways in every namespace, including Gateways without infrastructure parameters. See [Istio GatewayClass defaults](https://istio.io/latest/docs/tasks/traffic-management/ingress/gateway-api/#gatewayclass-defaults).

Existing GatewayClass defaults are reused when they specify the MetalLB class. Conflicting or duplicate defaults stop installation with an error. Gateway-specific infrastructure parameters take precedence; a NodePort or ClusterIP Service overlay must clear `loadBalancerClass` with `null`.

[examples/gateway-metallb.yaml](../examples/gateway-metallb.yaml) also sets the class explicitly, for compatibility with older oinc versions. From the repository root, with the addons and pool installed:

```bash
kubectl --context oinc apply -f examples/gateway-metallb.yaml
kubectl --context oinc -n consumer-gateways wait gateway.gateway.networking.k8s.io/example-gateway \
  --for=condition=Programmed --timeout=300s
kubectl --context oinc -n consumer-gateways get svc example-gateway-istio \
  -o jsonpath='{.spec.loadBalancerClass}{"\n"}{.status.loadBalancer.ingress}{"\n"}'
```

The Service should have class `oinc.io/metallb` and an ingress IP. Multiple Gateways can reference the same ConfigMap within one namespace. If a Gateway already has infrastructure parameters, add the Service class to its existing overlay. The class defaults apply without modifying consumer Gateway manifests.

### Migration from v0.4.3

v0.4.3 disabled MetalLB class scoping when an address pool was requested. v0.5.2 keeps `--lb-class=oinc.io/metallb` even with a pool, protecting MicroShift's class-less `openshift-ingress/router-default` Service. The GatewayClass defaults now provide that class for new consumer Gateways. Existing class-less Services need recreation because `loadBalancerClass` is immutable.

For disposable clusters, update oinc, recreate the cluster with `--metallb-address-pool auto`, then apply the consumer manifests. Back up anything that must survive cluster deletion.

To retain a cluster, save the affected Gateway manifests and add the infrastructure parameters. Create their ConfigMaps first, delete each affected Gateway with foreground cascading deletion, wait for its generated Service to disappear, then recreate it from the updated manifest. This interrupts traffic through that Gateway. For addon-owned Gateways, rerun `oinc addon install` with the original addon and instance flags after deletion so oinc recreates them. Redirect stdout with `>/dev/null` to force the non-interactive installer; the interactive planner may otherwise skip MCP when its controller and extension still exist. The Service class must be configured at creation; changing an existing Service's class is not a migration strategy. Do not remove MetalLB's scoping or change `router-default`.

## OLM compatibility

OINC includes OLM but installs most addons through manifests or Helm. `kuadrant@latest` uses the `quay.io/kuadrant/kuadrant-operator-catalog:latest` catalogue; pinned Kuadrant releases use Helm. `rhcl` installs from a Red Hat operator index with manual InstallPlan approval, see [RHCL](#rhcl). Validate catalogue format support, registry authentication and operator installation for the selected artifacts and MicroShift build. The presence of OLM alone does not establish those properties.

## Version pinning

Addons accept version overrides via `@` syntax:

```bash
oinc create --addons cert-manager@1.16.0,metallb@0.14.8
oinc addon install istio@1.28.0
```

Versions are parsed by `ParseAddonSpec` in `pkg/addons/addon.go` and passed to the addon via the `Configurable` interface.

## Dependency resolution

Dependencies are declared per-addon and resolved via topological sort (Kahn's algorithm) before installation. If you install `kuadrant`, its dependencies (gateway-api, cert-manager, metallb, istio) are automatically installed first.

## Adding a new addon

1. Create `pkg/addons/<name>.go`
2. Implement the `Addon` interface:
   ```go
   type Addon interface {
       Name() string
       Dependencies() []string
       Install(ctx context.Context, cfg *Config) error
       Ready(ctx context.Context, cfg *Config) error
   }
   ```
3. Optionally implement `Configurable` for version pinning:
   ```go
   type Configurable interface {
       SetOptions(opts map[string]string)
   }
   ```
   and `Validator` for pre-flight config checks, run at the start of `create` (before any container work) and before `addon install`:
   ```go
   type Validator interface {
       Validate() error
   }
   ```
   Further optional hooks in `pkg/addons/addon.go`: `ClusterValidator` (check the running cluster before anything is installed), `Alternative` (takes the place of another addon), `PullSecretUser` (mount the pull secret at create), `Versioned` (version step in the picker) and `Noted` (hint in listings).
4. Register in `init()`: `func init() { Register(&myAddon{}) }`
5. Add detection in `pkg/oinc/status.go` `addonChecks` for status display
6. Download through `applyManifestURL`, `download.URL` or `pullChart` so the addon gets [download retries](#download-retries); never pass a URL straight to curl or helm

## MicroShift-specific notes

- **SecurityContextConstraints**: OpenShift/MicroShift enforces SCCs. Some addons (metallb) need pods running as specific UIDs or with elevated privileges. The `grantSCC` helper in `metallb.go` adds service accounts to the `privileged` SCC.
- **Namespaces**: some addons create namespaces that already exist in MicroShift, so `ensureNamespace` is used to handle both create and no-op cases.
- **LoadBalancer services**: MicroShift's built-in service-lb binds host ports for LoadBalancer services; that is how Route traffic reaches the mapped ingress ports. The metallb addon is therefore scoped with `--lb-class=oinc.io/metallb` (injected into the manifests before apply) so it only manages services that set `spec.loadBalancerClass: oinc.io/metallb`; existing LoadBalancer services are not managed by metallb unless they set that class. Unscoped, metallb's controller claims class-less services such as `openshift-ingress/router-default` and, having no address pools, clears the status MicroShift wrote, which tears down the host port bindings and kills Route ingress.
