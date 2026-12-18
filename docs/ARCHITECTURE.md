# Architecture

## System overview

MTV Integrations runs as a single Deployment in the `open-cluster-management` namespace on the ACM hub cluster. It exposes four independent runtime components behind one binary (`cmd/main.go`):

```
┌──────────────────────────────────────────────────────────────┐
│  mtv-integrations-controller  (single binary)                │
│                                                              │
│  ┌────────────────────────┐  ┌─────────────────────────────┐ │
│  │  ManagedCluster         │  │  Plan Reconciler (CCLM)     │ │
│  │  Reconciler             │  │  OwnerRef on NetworkMap/    │ │
│  │  (controller-runtime)   │  │  StorageMap for cclm Plans  │ │
│  └──────────┬─────────────┘  └──────────┬──────────────────┘ │
│             │                           │                    │
│  ┌──────────┴─────────────┐  ┌──────────┴──────────────────┐ │
│  │  Plan Validation        │  │  Migration Advisor API      │ │
│  │  Webhook (:9443/TLS)    │  │  (:8082/HTTP)               │ │
│  │  /validate-plan         │  │  /api/v1/migration-targets  │ │
│  │                         │  │  /api/v1/proxy-cclm/ca-exchange│
│  └─────────────────────────┘  └─────────────────────────────┘ │
└──────────────────────────────────────────────────────────────┘
        │              │              │                │
        ▼              ▼              ▼                ▼
   ManagedCluster  Forklift CRDs  K8s Admission   Thanos / ACM
   resources       (Plans, Maps)  API server      Search API
```

## Component details

### ManagedCluster Reconciler

**Trigger:** ManagedCluster labeled `acm/cnv-operator-install: "true"`, plus ManagedServiceAccount token **Secret** updates in the cluster namespace and a periodic reconcile (~45m) as a safety net for MSA token rotation.

**What it creates (all named `<cluster>-mtv`):**

1. **ManagedServiceAccount** — in the cluster's namespace on the hub; enables token rotation for secure hub-to-spoke communication.
2. **ClusterPermission** — grants `cluster-admin` ClusterRoleBinding to the service account on the managed cluster.
3. **Provider Secret** — in the `mtv-integrations` namespace; contains kubeconfig token, CA cert, and a `cacert` key for MTV compatibility. Extra TLS-usable PEM certificates in `cacert` (custom CAs that `AppendCertsFromPEM` would accept) are preserved; junk and non-x509 PEM are stripped. The MSA `ca.crt` is appended if missing. `token` continues to track MSA token rotation. Operator steps: [Custom CA for MTV provider secrets](CUSTOM_CA.md).
4. **Forklift Provider CR** — registers the cluster as an OpenShift-type provider in the `mtv-integrations` namespace.

**Cleanup:** finalizer (`mtv-integrations.open-cluster-management.io/resource-cleanup`) ensures all four resources are removed when the label is removed or the cluster is deleted.

**Key design choice:** Provider and ClusterPermission resources use `dynamic.Interface` with hand-built `unstructured.Unstructured` payloads (see `controllers/payloads.go`) rather than generated typed clients, because these CRDs are external and may not be installed.

**Sequencing:** the Provider CR is only created after the Secret is ready (contains a valid token), ensuring authentication details are in place before MTV tries to use the provider.

### Plan Reconciler (CCLM ownership)

**Trigger:** Forklift Plan resources labeled `app.kubernetes.io/created-by: cclm`.

**Purpose:** when the CCLM (Cluster Lifecycle Manager) creates a Plan with its associated NetworkMap and StorageMap, this controller stamps an `OwnerReference` on the NetworkMap and StorageMap pointing back to the Plan. This ensures Kubernetes garbage-collects the maps when the Plan is deleted.

**Soft failure:** if Forklift CRDs are not installed on the hub, the controller logs a warning and starts a background watcher that retries when the CRDs become available, rather than failing fatally.

### Plan Validation Webhook

**Endpoint:** `/validate-plan` on the webhook server (port 9443, TLS).

Hub **TLSSecurityProfile** (min TLS version, ciphers, TLS groups) applies to the webhook and secure metrics servers; see [TLS security profile](TLS_SECURITY_PROFILE.md).

**Operations:** intercepts `CREATE` and `UPDATE` of `forklift.konveyor.io/v1beta1` Plan resources.

**Authorization flow:**
1. Extract destination provider name (must end with `-mtv`) → derive managed cluster name.
2. Read `spec.targetNamespace` from the Plan.
3. Impersonate the requesting user via a dynamic client.
4. GET cluster-scoped `UserPermission` resources — by default checks `managedcluster:admin`, `kubevirt.io:admin`, and `kubevirt.io:edit` (from `clusterview.open-cluster-management.io/v1alpha1`).
5. Allow if **any** permission has a `status.bindings` entry for that cluster whose `namespaces` list includes `*` or the target namespace.
6. Deny with a descriptive error otherwise.

**Testing note:** standard Kubernetes rejects `:` in resource names, so e2e/kind tests set the `MTV_USERPERMISSION_NAMES` env var to override resource names with DNS-safe alternatives.

### Migration Advisor API

**Endpoint:** `/api/v1/migration-targets` (port 8082, plain HTTP — no TLS required).

**Purpose:** given a source VM (cluster, namespace, name), score all candidate ACM-managed clusters and recommend the best migration target.

**Data flow:**
1. **VM Fetcher** (`vm_fetcher.go`) — queries ACM Search API (GraphQL) to get the source VM's CPU, memory, and volumes.
2. **Observability Client** (`observability_client.go`) — queries Thanos for per-node CPU/memory allocatable and Ceph cluster metrics across all managed clusters.
3. **Search Client** (`search_client.go`) — queries ACM Search for StorageClass provisioners on clusters labeled `acm/cnv-operator-install=true`.
4. **Scorer** (`scorer.go`) — filters clusters that can't fit the VM, then scores remaining candidates on CPU availability, memory availability, and storage compatibility.
5. **Handler** (`handler.go`) — orchestrates the above, returns ranked candidates with a top recommendation.

**Caching:** cluster-wide data (node metrics, Ceph metrics, StorageClasses) is cached with a configurable TTL (default 30s) using `singleflight` to deduplicate concurrent refreshes.

**HTTP client:** `httpclient.go` builds an `*http.Client` that authenticates with the bearer token from the rest config and trusts both the cluster API server CA and the OpenShift service CA (from a mounted ConfigMap at `/var/run/secrets/service-ca/service-ca.crt`). This is required for in-cluster HTTPS services like `search-search-api` that are signed by the OpenShift Service CA.

**Endpoint discovery:** on each advisor cluster-data refresh, `cmd/main.go` finds the Search CR and resolves its namespace for the Search API service or `search-api` Route. At startup it discovers the Thanos Query Frontend through the `rbac-query-proxy` Route in `open-cluster-management-observability`. Flags `--search-api-endpoint` and `--thanos-host` override discovery for local development.

### Proxy CCLM CA exchange API

**Endpoint:** `POST /api/v1/proxy-cclm/ca-exchange` (same HTTP server and port **8082** as migration advisor).

**Purpose:** bidirectional trust setup for cross-cluster live migration (Proxy datapath): copy peer material from each spoke’s `kubevirt-ca` into the other spoke’s `kubevirt-external-ca`, then wait for KubeVirt to merge trust into `kubevirt-ca`. Replaces manual Step 3 in `docs/azure-cclm-proxy-setup.md` when both clusters are MTV-onboarded and labeled for proxy CCLM.

**Preflight (hub only):** both `clusterA` and `clusterB` must exist as `ManagedCluster` resources with label **`acm/proxy-cclm=true`** before any spoke API call. Otherwise the handler returns HTTP **400** / `PROXY_CCLM_NOT_ENABLED`.

**Implementation:** `controllers/cclmca/` (`handler.go`, `exchange.go`, `clusters.go`, `spoke.go`, `lock.go`, `certs.go`). Full API contract: [CCLM CA exchange API](CCLM_CA_EXCHANGE_API.md).

**Authorization:** Bearer token; **required:** **`kubevirt.io:admin`** **`UserPermission`** on both request clusters (MRA) and hub RBAC to **`get`** `userpermissions` (2.17 workaround or 5.1+ fleet roles). Fleet MRA is optional. Hub preflight **`CheckCallerAuthorizedForClusters`** enforces kubevirt only. Spoke ConfigMap access uses the MTV **`mtv-integrations/<cluster>-mtv`** ManagedServiceAccount token through **cluster-proxy**, not the caller’s hub token.

## Addons (YAML-only)

Under `addons/`, the OCM AddOnTemplate manifests and supporting addon resources:

- **CNV Addon** (`cnv-addon/`) — installs the KubeVirt Hyperconverged operator on clusters labeled `acm/cnv-operator-install: "true"` with OperatorPolicy. A managed ConfigurationPolicy creates a missing HyperConverged resource after the OperatorPolicy reports `Compliant`. OperatorPolicy compliance does not check webhook endpoint readiness.
- **MTV Addon** (`mtv-addon/`) — installs the MTV operator in `openshift-mtv` via OperatorPolicy. A managed ConfigurationPolicy creates a missing `ForkliftController` and `mtv-integrations` Namespace after the OperatorPolicy reports `Compliant`. ManifestWork does not apply those CRs directly (klusterlet-work-sa is not required to have forklift RBAC).

Both require ACM and the Policy addon. Their manifests can be applied directly with `oc apply -f` or rendered from the Helm chart; the Go controller does not manage them.

## Key data flows

### Provider onboarding (ManagedCluster reconciler)

```
ManagedCluster (acm/cnv-operator-install=true label added)
  → Reconciler creates ManagedServiceAccount
  → MSAA controller creates ServiceAccount + token on spoke
  → Token appears in Secret on hub
  → Reconciler creates ClusterPermission (cluster-admin on spoke)
  → Reconciler creates Provider Secret (token + CA in mtv-integrations namespace)
  → Reconciler creates Forklift Provider CR
  → MTV can now use the cluster as a migration source/target
```

### CCLM Plan ownership (Plan reconciler)

```
CCLM creates Plan + NetworkMap + StorageMap (all labeled created-by=cclm)
  → Plan reconciler detects the Plan
  → Reads spec.map.network and spec.map.storage refs
  → Sets OwnerReference on NetworkMap and StorageMap → Plan
  → Kubernetes GC deletes maps when Plan is deleted
```

### Plan authorization (webhook)

```
User submits Plan CREATE/UPDATE
  → API server calls /validate-plan
  → Webhook extracts destination provider + target namespace
  → Webhook impersonates user, GETs UserPermission resources
  → Checks bindings for cluster + namespace match
  → Allow or Deny
```

### Migration target scoring (advisor)

```
GET /api/v1/migration-targets?cluster=X&namespace=Y&name=Z
  → Fetch source VM info from ACM Search API
  → Fetch node metrics from Thanos (all clusters)
  → Fetch Ceph metrics from Thanos
  → Fetch StorageClasses from ACM Search
  → Filter clusters that can't fit the VM
  → Score remaining clusters (CPU + memory + storage)
  → Return ranked candidates + recommendation
```

### Proxy CCLM CA exchange

```
POST /api/v1/proxy-cclm/ca-exchange  (Bearer token)
  → Authorize caller for clusterA and clusterB
  → GET ManagedCluster clusterA, clusterB on hub
  → Require label acm/proxy-cclm=true on each
  → Spoke clients: MTV provider token via hub cluster-proxy user-server ({base}/{cluster}/api/...)
  → Read kubevirt-ca; optional clearKubevirtCA (POST body) then CNV refresh on spokes that need writes
  → Merge trust via kubevirt-external-ca; hub Leases serialize concurrent exchanges per cluster
  → Return per-cluster verification status (or 400/409/502/504)
```
