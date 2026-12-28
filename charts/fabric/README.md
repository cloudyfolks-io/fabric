# fabric Helm chart

![Version: 2.0.0-rc.1](https://img.shields.io/badge/Version-2.0.0--rc.1-informational?style=flat-square)

fabric is a Kubernetes network fabric for multi-tenant clouds. The project started as a fork of Kube-OVN and is now a standalone project.
CRDs ship in the embedded `fabric-crds` subchart, so `helm upgrade` keeps them up to date. Set `crds.enabled=false` to manage CRDs yourself.

## Installing the Chart

### From OCI Registry

The Helm chart is available from GitHub Container Registry:

```bash
helm install fabric oci://ghcr.io/cloudyfolks-io/charts/fabric --version 2.0.0-rc.1
```

### From Source

```bash
helm install fabric ./charts/fabric
```

## How to install fabric on Talos Linux

To install fabric on Talos Linux, declare the **OpenvSwitch** module in the `machine` config of your Talos install:

```yaml
machine:
  kernel:
    modules:
    - name: openvswitch
```

Then use the following options to install this chart:

```yaml
ovsOvn:
  disableModulesManagement: true
  ovsDirectory: "/var/lib/openvswitch"
  ovnDirectory: "/var/lib/ovn"
  ovsIpsecKeysDirectory: "/var/lib/ovs_ipsec_keys"
cni:
  mountToolingDirectory: false
```

All three `ovsOvn` directories must point outside `/etc`, which is read-only on Talos. `ovsIpsecKeysDirectory`
only becomes a host mount when `features.enableOvnIpsec` is enabled. Set it up front so that IPSEC does not fail
later with `mkdir /etc/origin: read-only file system`.

## How to regenerate this README

This README is generated with [helm-docs](https://github.com/norwoodj/helm-docs). Run `helm-docs` in this folder to regenerate the documented values.

## Values

<h3>CNI agent configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>agent</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for fabric-cni, the agent responsible for handling CNI requests from the CRI.</td>
		</tr>
		<tr>
			<td>agent.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level agent objects (resources under templates/agent)</td>
		</tr>
		<tr>
			<td>agent.dpdkTunnelInterface</td>
			<td>string</td>
			<td><pre lang="json">
"br-phy"
</pre>
</td>
			<td>Name of the DPDK tunnel interface.</td>
		</tr>
		<tr>
			<td>agent.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to fabric-cni pods.</td>
		</tr>
		<tr>
			<td>agent.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for fabric-cni. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>agent.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>agent.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>agent.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>agent.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>agent.interface</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Interface used for inter-host pod communication. A NIC name or comma-separated regular expressions. When empty, the interface that owns the pod IP or the node internal IP is used.</td>
		</tr>
		<tr>
			<td>agent.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level agent objects (resources under templates/agent)</td>
		</tr>
		<tr>
			<td>agent.metrics</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Agent metrics configuration.</td>
		</tr>
		<tr>
			<td>agent.metrics.port</td>
			<td>int</td>
			<td><pre lang="json">
10665
</pre>
</td>
			<td>Configure the port on which the agent service will serve metrics.</td>
		</tr>
		<tr>
			<td>agent.mirroring</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Mirroring of the traffic for debug or analysis. See the upstream Kube-OVN documentation: https://kubeovn.github.io/docs/stable/en/guide/mirror/</td>
		</tr>
		<tr>
			<td>agent.mirroring.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable mirroring of the traffic.</td>
		</tr>
		<tr>
			<td>agent.mirroring.interface</td>
			<td>string</td>
			<td><pre lang="json">
"mirror0"
</pre>
</td>
			<td>Interface on which to send the mirrored traffic.</td>
		</tr>
		<tr>
			<td>agent.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to the agent pods (fabric-cni)</td>
		</tr>
		<tr>
			<td>agent.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to the agent pods (fabric-cni)</td>
		</tr>
		<tr>
			<td>agent.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "1000m",
    "ephemeral-storage": "1Gi",
    "memory": "1Gi"
  },
  "requests": {
    "cpu": "100m",
    "memory": "100Mi"
  }
}
</pre>
</td>
			<td>Agent daemon resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>agent.serviceMonitor</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Agent serviceMonitor configuration.</td>
		</tr>
		<tr>
			<td>agent.serviceMonitor.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the ServiceMonitor for the agent.</td>
		</tr>
	</tbody>
</table>
<h3>Network API</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>api</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>The API network.cloudyfolks.io.</td>
		</tr>
		<tr>
			<td>api.lockRecords</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Let only Fabric and system:masters write the objects of fabric.cloudyfolks.io and IPAllocations. Set to false when something else writes them, as apiNad.enabled does.</td>
		</tr>
	</tbody>
</table>
<h3>API Network Attachment Definition configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>apiNad</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>API NetworkAttachmentDefinition to give some pods (for example CoreDNS) in custom VPCs access to the K8S API. This requires Multus to be installed.</td>
		</tr>
		<tr>
			<td>apiNad.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the creation of the API NAD. Its Subnet needs api.lockRecords=false.</td>
		</tr>
		<tr>
			<td>apiNad.name</td>
			<td>string</td>
			<td><pre lang="json">
"ovn-kubernetes-api"
</pre>
</td>
			<td>Name of the NAD.</td>
		</tr>
		<tr>
			<td>apiNad.provider</td>
			<td>string</td>
			<td><pre lang="json">
"{{ .Values.apiNad.name }}.{{ .Values.namespace }}.fabric"
</pre>
</td>
			<td>Name of the provider, must be in the form "nadName.nadNamespace.fabric".</td>
		</tr>
		<tr>
			<td>apiNad.subnet</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Subnet associated with the NAD, it will have full access to the API server.</td>
		</tr>
		<tr>
			<td>apiNad.subnet.cidrBlock</td>
			<td>string</td>
			<td><pre lang="json">
"100.100.0.0/16,fd00:100:100::/112"
</pre>
</td>
			<td>CIDR block used by the API subnet.</td>
		</tr>
		<tr>
			<td>apiNad.subnet.name</td>
			<td>string</td>
			<td><pre lang="json">
"ovn-kubernetes-api"
</pre>
</td>
			<td>Name of the subnet.</td>
		</tr>
		<tr>
			<td>apiNad.subnet.protocol</td>
			<td>string</td>
			<td><pre lang="json">
"Dual"
</pre>
</td>
			<td>Protocol for the API subnet.</td>
		</tr>
	</tbody>
</table>
<h3>OVN-central daemon configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>central</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for ovn-central, the daemon containing the northbound/southbound DBs and northd.</td>
		</tr>
		<tr>
			<td>central.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level ovn-central objects (resources under templates/central)</td>
		</tr>
		<tr>
			<td>central.electionTimer</td>
			<td>int</td>
			<td><pre lang="json">
0
</pre>
</td>
			<td>Raft election timer of the OVN NB and SB databases, in milliseconds. 0 keeps the current timer: 5000 ms in the Fabric image (OVN upstream uses 1000). The leader applies a new value step by step, because a change may at most double the timer. Accepted values are 0 and 100 to 600000.</td>
		</tr>
		<tr>
			<td>central.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to ovn-central pods.</td>
		</tr>
		<tr>
			<td>central.hcp</td>
			<td>object</td>
			<td><pre lang="json">
{
  "enabled": false,
  "namespace": "hcp",
  "nbAddress": "",
  "replicas": 3,
  "sbAddress": "",
  "service": {
    "nbNodePort": 30641,
    "sbNodePort": 30642,
    "type": "NodePort"
  },
  "storage": {
    "size": "5Gi",
    "storageClassName": ""
  }
}
</pre>
</td>
			<td>Deploy ovn-central as a PVC-backed StatefulSet that can be exposed to workload clusters.</td>
		</tr>
		<tr>
			<td>central.hcp.nbAddress</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>OVN NB address used by workload clusters, for example tcp:ovn-nb.example.com:6641.</td>
		</tr>
		<tr>
			<td>central.hcp.sbAddress</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>OVN SB address used by workload clusters, for example tcp:ovn-sb.example.com:6642.</td>
		</tr>
		<tr>
			<td>central.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for ovn-central. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>central.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>central.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>central.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>central.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>central.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level ovn-central objects (resources under templates/central)</td>
		</tr>
		<tr>
			<td>central.nodeAffinity</td>
			<td>object</td>
			<td><pre lang="json">
{
  "preferredDuringSchedulingIgnoredDuringExecution": [],
  "requiredDuringSchedulingIgnoredDuringExecution": []
}
</pre>
</td>
			<td>Node affinity configuration for ovn-central. See https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity</td>
		</tr>
		<tr>
			<td>central.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Preferred node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>central.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Required node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>central.ovnLeaderProbeInterval</td>
			<td>int</td>
			<td><pre lang="json">
5
</pre>
</td>
			<td>Interval, in seconds, at which ovn-central checks the OVN database leader.</td>
		</tr>
		<tr>
			<td>central.ovnNorthdNThreads</td>
			<td>int</td>
			<td><pre lang="json">
1
</pre>
</td>
			<td>Number of ovn-northd worker threads.</td>
		</tr>
		<tr>
			<td>central.ovnNorthdProbeInterval</td>
			<td>int</td>
			<td><pre lang="json">
5000
</pre>
</td>
			<td>Probe interval, in milliseconds, between ovn-northd and the OVN NB/SB databases (NB_Global options:northd_probe_interval).</td>
		</tr>
		<tr>
			<td>central.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to ovn-central pods.</td>
		</tr>
		<tr>
			<td>central.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to ovn-central pods.</td>
		</tr>
		<tr>
			<td>central.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "3",
    "ephemeral-storage": "1Gi",
    "memory": "4Gi"
  },
  "requests": {
    "cpu": "300m",
    "memory": "200Mi"
  }
}
</pre>
</td>
			<td>ovn-central resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
	</tbody>
</table>
<h3>Global parameters</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>clusterDomain</td>
			<td>string</td>
			<td><pre lang="json">
"cluster.local"
</pre>
</td>
			<td>Domain used by the cluster.</td>
		</tr>
		<tr>
			<td>fullnameOverride</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Full name override.</td>
		</tr>
		<tr>
			<td>global</td>
			<td>object</td>
			<td><pre lang="json">
{
  "images": {
    "envoy": {
      "repository": "docker.io/envoyproxy/envoy",
      "tag": "distroless-v1.39.6@sha256:1cac8b3a2f72d5a0918f54d7b49e68aae0b0ba325c2d50c8a9a3fff7a4d1f994"
    },
    "fabric": {
      "repository": "fabric",
      "tag": "v2.0.0-rc.1"
    }
  },
  "registry": {
    "address": "ghcr.io/cloudyfolks-io",
    "imagePullSecrets": []
  }
}
</pre>
</td>
			<td>Global configuration.</td>
		</tr>
		<tr>
			<td>image</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Image configuration.</td>
		</tr>
		<tr>
			<td>image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
"IfNotPresent"
</pre>
</td>
			<td>Pull policy for all images.</td>
		</tr>
		<tr>
			<td>installMode</td>
			<td>string</td>
			<td><pre lang="json">
"full"
</pre>
</td>
			<td>Which parts of the chart to render. Can be either full, controlPlaneOnly or dataPlaneOnly. controlPlaneOnly renders ovn-central with its services and RBAC. dataPlaneOnly renders the other components against a remote ovn-central, configured via central.hcp.</td>
		</tr>
		<tr>
			<td>masterNodes</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Comma-separated list of IPs for each master node. If not specified, fallback to auto-identifying masters based on "masterNodesLabels"</td>
		</tr>
		<tr>
			<td>masterNodesLabels</td>
			<td>object</td>
			<td><pre lang="json">
{
  "fabric/role": "master"
}
</pre>
</td>
			<td>Labels used to auto-identify masters. Any node that has one of these labels is a master node, for example `node-role.kubernetes.io/control-plane: ""`. Note: This feature uses the Helm "lookup" function, which is not compatible with tools such as ArgoCD.</td>
		</tr>
		<tr>
			<td>nameOverride</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Name override.</td>
		</tr>
		<tr>
			<td>namespace</td>
			<td>string</td>
			<td><pre lang="json">
"kube-system"
</pre>
</td>
			<td>Namespace in which the CNI is deployed.</td>
		</tr>
	</tbody>
</table>
<h3>CNI configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>cni</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>CNI binary/configuration injected on the nodes.</td>
		</tr>
		<tr>
			<td>cni.binaryDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/opt/cni/bin"
</pre>
</td>
			<td>Location on the node where the agent installs the fabric CNI binary.</td>
		</tr>
		<tr>
			<td>cni.configDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/etc/cni/net.d"
</pre>
</td>
			<td>Location of the CNI configuration on the node.</td>
		</tr>
		<tr>
			<td>cni.configPriority</td>
			<td>string</td>
			<td><pre lang="json">
"01"
</pre>
</td>
			<td>Priority of fabric within the CNI configuration directory on the node. Should be a string representing a double-digit integer.</td>
		</tr>
		<tr>
			<td>cni.localConfigFile</td>
			<td>string</td>
			<td><pre lang="json">
"/fabric/01-fabric.conflist"
</pre>
</td>
			<td>Location of the CNI configuration inside the agent's pod.</td>
		</tr>
		<tr>
			<td>cni.mountConfigDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/etc/cni/net.d"
</pre>
</td>
			<td>Location of the CNI configuration to be mounted inside the pod.</td>
		</tr>
		<tr>
			<td>cni.mountToolingDirectory</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Whether to mount the node's tooling directory into the pod.</td>
		</tr>
		<tr>
			<td>cni.nonPrimaryCNI</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Whether to use fabric as a non-primary CNI. When set to true, fabric does not allocate or handle primary network interfaces. Interfaces are created using Network Attachment Definitions (NADs)</td>
		</tr>
		<tr>
			<td>cni.toolingDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/usr/local/bin"
</pre>
</td>
			<td>Location on the node where the CNI installs the fabric tooling.</td>
		</tr>
	</tbody>
</table>
<h3>fabric-controller configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>controller</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for fabric-controller, the controller responsible for syncing K8s with OVN.</td>
		</tr>
		<tr>
			<td>controller.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level fabric-controller objects (resources under templates/controller)</td>
		</tr>
		<tr>
			<td>controller.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to fabric-controller pods.</td>
		</tr>
		<tr>
			<td>controller.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for fabric-controller. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>controller.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>controller.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>controller.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>controller.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>controller.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level fabric-controller objects (resources under templates/controller)</td>
		</tr>
		<tr>
			<td>controller.leaderElection</td>
			<td>object</td>
			<td><pre lang="json">
{
  "leaseDuration": "",
  "renewDeadline": "",
  "retryPeriod": ""
}
</pre>
</td>
			<td>Leader election timing configuration. The lease duration must be greater than the renew deadline plus the retry period, so that a leader that cannot renew stops before another replica takes the lease.</td>
		</tr>
		<tr>
			<td>controller.leaderElection.leaseDuration</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Duration non-leader candidates wait after observing a renewal before attempting to acquire leadership. Empty uses the controller default of 30s.</td>
		</tr>
		<tr>
			<td>controller.leaderElection.renewDeadline</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Duration the acting leader retries refreshing leadership before giving up. Empty uses the controller default of 20s.</td>
		</tr>
		<tr>
			<td>controller.leaderElection.retryPeriod</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Duration leader election clients wait between attempts. Empty uses the controller default of 6s.</td>
		</tr>
		<tr>
			<td>controller.metrics</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Controller metrics configuration.</td>
		</tr>
		<tr>
			<td>controller.metrics.port</td>
			<td>int</td>
			<td><pre lang="json">
10660
</pre>
</td>
			<td>Configure the port on which the controller service will serve metrics.</td>
		</tr>
		<tr>
			<td>controller.nodeAffinity</td>
			<td>object</td>
			<td><pre lang="json">
{
  "preferredDuringSchedulingIgnoredDuringExecution": [],
  "requiredDuringSchedulingIgnoredDuringExecution": []
}
</pre>
</td>
			<td>Node affinity configuration for fabric-controller. See https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity</td>
		</tr>
		<tr>
			<td>controller.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Preferred node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>controller.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Required node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>controller.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to fabric-controller pods.</td>
		</tr>
		<tr>
			<td>controller.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to fabric-controller pods.</td>
		</tr>
		<tr>
			<td>controller.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "1000m",
    "ephemeral-storage": "1Gi",
    "memory": "1Gi"
  },
  "requests": {
    "cpu": "200m",
    "memory": "200Mi"
  }
}
</pre>
</td>
			<td>fabric-controller resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>controller.serviceMonitor</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Controller serviceMonitor configuration.</td>
		</tr>
		<tr>
			<td>controller.serviceMonitor.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the ServiceMonitor for fabric-controller.</td>
		</tr>
	</tbody>
</table>
<h3>Extra objects</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>extraObjects</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Array of extra Kubernetes manifests to deploy. Each item can use Helm (Go) templating.</td>
		</tr>
	</tbody>
</table>
<h3>Opt-in/out Features</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>features</td>
			<td>object</td>
			<td><pre lang="json">
{
  "ENABLE_ANP": false,
  "ENABLE_BIND_LOCAL_IP": true,
  "LS_CT_SKIP_DST_LPORT_IPS": true,
  "LS_DNAT_MOD_DL_DST": true,
  "OVSDB_CON_TIMEOUT": 3,
  "OVSDB_INACTIVITY_TIMEOUT": 10,
  "enableHardwareOffload": false,
  "enableHostTunnelSrc": false,
  "enableKeepVmIps": true,
  "enableLiveMigrationOptimization": true,
  "enableLoadbalancer": true,
  "enableNetworkPolicies": true,
  "enableOvnInterconnections": false,
  "enableOvnIpsec": false,
  "enableOvnLbPreferLocal": false,
  "enableOvnLbSvc": false,
  "enableSecureServing": false,
  "enableTproxy": false,
  "enableU2OInterconnections": false
}
</pre>
</td>
			<td>Features of fabric to enable or disable.</td>
		</tr>
		<tr>
			<td>features.enableHardwareOffload</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable hardware offloads</td>
		</tr>
		<tr>
			<td>features.enableHostTunnelSrc</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Allow a /32 address to be selected as the tunnel source (required on clouds that assign /32 to the host interface)</td>
		</tr>
		<tr>
			<td>features.enableKeepVmIps</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable persistent VM IPs</td>
		</tr>
		<tr>
			<td>features.enableLiveMigrationOptimization</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable optimized live migrations for VMs</td>
		</tr>
		<tr>
			<td>features.enableLoadbalancer</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable fabric load balancers</td>
		</tr>
		<tr>
			<td>features.enableNetworkPolicies</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable fabric network policies</td>
		</tr>
		<tr>
			<td>features.enableOvnInterconnections</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable OVN interconnections</td>
		</tr>
		<tr>
			<td>features.enableOvnIpsec</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable IPSEC</td>
		</tr>
		<tr>
			<td>features.enableOvnLbPreferLocal</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Prefer the local chassis backend on OVN loadbalancers</td>
		</tr>
		<tr>
			<td>features.enableOvnLbSvc</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Serve loadbalancer services natively with OVN router load balancers</td>
		</tr>
		<tr>
			<td>features.enableSecureServing</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable secure serving</td>
		</tr>
		<tr>
			<td>features.enableTproxy</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable TProxy</td>
		</tr>
		<tr>
			<td>features.enableU2OInterconnections</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable underlay to overlay interconnections</td>
		</tr>
		<tr>
			<td>handoff</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Operator-managed, fenced IPv4 public handoff. See docs/gateway-handoff.md.</td>
		</tr>
	</tbody>
</table>
<h3>FRR agent configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>frr.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level fabric-frr objects (resources under templates/frr)</td>
		</tr>
		<tr>
			<td>frr.args</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Args passed to the fabric-frr agent.</td>
		</tr>
		<tr>
			<td>frr.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the fabric-frr agent for VPC dynamic routing advertisement.</td>
		</tr>
		<tr>
			<td>frr.frrImage</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "IfNotPresent",
  "repository": "quay.io/frrouting/frr",
  "tag": "10.7.0"
}
</pre>
</td>
			<td>Image settings for the FRR routing daemon container.</td>
		</tr>
		<tr>
			<td>frr.frrImage.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
"IfNotPresent"
</pre>
</td>
			<td>FRR image pull policy.</td>
		</tr>
		<tr>
			<td>frr.frrImage.repository</td>
			<td>string</td>
			<td><pre lang="json">
"quay.io/frrouting/frr"
</pre>
</td>
			<td>FRR image repository.</td>
		</tr>
		<tr>
			<td>frr.frrImage.tag</td>
			<td>string</td>
			<td><pre lang="json">
"10.7.0"
</pre>
</td>
			<td>FRR image tag.</td>
		</tr>
		<tr>
			<td>frr.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for the fabric-frr agent. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>frr.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>frr.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>frr.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>frr.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>frr.metrics</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>fabric-frr metrics configuration.</td>
		</tr>
		<tr>
			<td>frr.metrics.port</td>
			<td>int</td>
			<td><pre lang="json">
10668
</pre>
</td>
			<td>Configure the port on which the fabric-frr service will serve metrics.</td>
		</tr>
		<tr>
			<td>frr.nodeSelector</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Node selector to restrict the deployment of the FRR agent to specific nodes, merged with the built-in external-gw selector.</td>
		</tr>
		<tr>
			<td>frr.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to fabric-frr pods.</td>
		</tr>
		<tr>
			<td>frr.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {},
  "requests": {
    "cpu": "100m",
    "memory": "100Mi"
  }
}
</pre>
</td>
			<td>fabric-frr agent resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
	</tbody>
</table>
<h3>Gateway configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>gateway</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>The platform gateway: the Gateway API served by Envoy. Envoy runs as a DaemonSet in the namespace fabric-gateway. No process runs the gateway controller yet, so it serves nothing.</td>
		</tr>
		<tr>
			<td>gateway.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Run Envoy. No process serves its configuration yet. Kubernetes 1.30 or newer is needed.</td>
		</tr>
		<tr>
			<td>gateway.nodeSelector</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Nodes that run Envoy. Empty means every node.</td>
		</tr>
		<tr>
			<td>gateway.transitCIDR</td>
			<td>string</td>
			<td><pre lang="json">
"100.112.0.0/16"
</pre>
</td>
			<td>Range of the network between Envoy and VPCs. It is `transit-cidr` of the ConfigMap fabric-network-config.</td>
		</tr>
		<tr>
			<td>gateway.vpcBackends.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Give Envoy a second interface on the transit network, for backends in VPCs. This requires Multus.</td>
		</tr>
		<tr>
			<td>gateway.xdsPort</td>
			<td>int</td>
			<td><pre lang="json">
18000
</pre>
</td>
			<td>Port on which fabric-controller serves Envoy. It is `xds-port` of the ConfigMap fabric-network-config.</td>
		</tr>
	</tbody>
</table>
<h3>Grafana dashboards configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>grafanaDashboards</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration of the Grafana dashboard ConfigMaps, automatically picked up by the kube-prometheus-stack Grafana sidecar. One ConfigMap is emitted per dashboard under charts/fabric/dashboards.</td>
		</tr>
		<tr>
			<td>grafanaDashboards.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations added to the dashboard ConfigMaps.</td>
		</tr>
		<tr>
			<td>grafanaDashboards.datasource</td>
			<td>string</td>
			<td><pre lang="json">
"Prometheus"
</pre>
</td>
			<td>Name of the Grafana Prometheus datasource the dashboards should use. The bundled JSON files were exported from Grafana with `${DS_PROMETHEUS}` placeholders that are only resolved during UI import, not when loaded by the sidecar. The chart rewrites those placeholders to this value at render time so panels resolve to an existing datasource.  Must match `^[A-Za-z0-9_.-]+$`. The value is interpolated verbatim into dashboard JSON, so characters like quotes, backslashes or newlines would produce invalid JSON; the chart fails rendering if the constraint is violated. If your datasource name contains other characters, rename it.</td>
		</tr>
		<tr>
			<td>grafanaDashboards.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the Grafana dashboard ConfigMaps.</td>
		</tr>
		<tr>
			<td>grafanaDashboards.labels</td>
			<td>object</td>
			<td><pre lang="json">
{
  "grafana_dashboard": "1"
}
</pre>
</td>
			<td>Labels added to the dashboard ConfigMaps. The default label matches the kube-prometheus-stack Grafana sidecar convention.</td>
		</tr>
		<tr>
			<td>grafanaDashboards.namespace</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Namespace override for the dashboard ConfigMaps. Defaults to .Values.namespace when empty.</td>
		</tr>
	</tbody>
</table>
<h3>OVN IC controller configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>ic</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for the OVN interconnection (IC) controller.</td>
		</tr>
		<tr>
			<td>ic.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to ovn-ic-controller pods.</td>
		</tr>
		<tr>
			<td>ic.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for the OVN IC controller. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>ic.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>ic.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>ic.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>ic.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>ic.nodeAffinity</td>
			<td>object</td>
			<td><pre lang="json">
{
  "preferredDuringSchedulingIgnoredDuringExecution": [],
  "requiredDuringSchedulingIgnoredDuringExecution": []
}
</pre>
</td>
			<td>Node affinity configuration for the OVN IC controller. See https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity</td>
		</tr>
		<tr>
			<td>ic.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Preferred node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>ic.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Required node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
	</tbody>
</table>
<h3>Kubelet configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>kubelet</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Kubelet configuration.</td>
		</tr>
		<tr>
			<td>kubelet.directory</td>
			<td>string</td>
			<td><pre lang="json">
"/var/lib/kubelet"
</pre>
</td>
			<td>Directory in which the kubelet operates.</td>
		</tr>
	</tbody>
</table>
<h3>Logging configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>logging</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Logging configuration for all the daemons.</td>
		</tr>
		<tr>
			<td>logging.directory</td>
			<td>string</td>
			<td><pre lang="json">
"/var/log"
</pre>
</td>
			<td>Directory in which to write the logs.</td>
		</tr>
	</tbody>
</table>
<h3>OVN monitoring daemon configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>monitor</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for fabric-monitor, the agent monitoring and returning metrics for the northbound/southbound DBs and northd.</td>
		</tr>
		<tr>
			<td>monitor.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level fabric-monitor objects (resources under templates/monitor)</td>
		</tr>
		<tr>
			<td>monitor.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to fabric-monitor pods.</td>
		</tr>
		<tr>
			<td>monitor.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for fabric-monitor. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>monitor.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>monitor.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>monitor.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>monitor.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>monitor.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level fabric-monitor objects (resources under templates/monitor)</td>
		</tr>
		<tr>
			<td>monitor.metrics</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>fabric-monitor metrics configuration.</td>
		</tr>
		<tr>
			<td>monitor.metrics.port</td>
			<td>int</td>
			<td><pre lang="json">
10661
</pre>
</td>
			<td>Configure the port on which the fabric-monitor service will serve metrics.</td>
		</tr>
		<tr>
			<td>monitor.nodeAffinity</td>
			<td>object</td>
			<td><pre lang="json">
{
  "preferredDuringSchedulingIgnoredDuringExecution": [],
  "requiredDuringSchedulingIgnoredDuringExecution": []
}
</pre>
</td>
			<td>Node affinity configuration for fabric-monitor. See https://kubernetes.io/docs/concepts/scheduling-eviction/assign-pod-node/#node-affinity</td>
		</tr>
		<tr>
			<td>monitor.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Preferred node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>monitor.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Required node affinity terms. Each entry is a set of matchExpressions combined with AND. Entries are combined with OR. Example entry: `matchExpressions: [{key: topology.kubernetes.io/zone, operator: In, values: [antarctica-east1]}]`.</td>
		</tr>
		<tr>
			<td>monitor.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to fabric-monitor pods.</td>
		</tr>
		<tr>
			<td>monitor.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to fabric-monitor pods.</td>
		</tr>
		<tr>
			<td>monitor.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "200m",
    "ephemeral-storage": "1Gi",
    "memory": "200Mi"
  },
  "requests": {
    "cpu": "200m",
    "memory": "200Mi"
  }
}
</pre>
</td>
			<td>fabric-monitor resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>monitor.serviceMonitor</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>fabric-monitor serviceMonitor configuration.</td>
		</tr>
		<tr>
			<td>monitor.serviceMonitor.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the ServiceMonitor for the fabric-monitor.</td>
		</tr>
	</tbody>
</table>
<h3>Network Policies</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>networkPolicies.enforcement</td>
			<td>string</td>
			<td><pre lang="json">
"standard"
</pre>
</td>
			<td>Enforcement level of network policies when they get applied (can be: standard, lax). Enforcement "standard" blocks everything except what is allowed by the network policies. Enforcement "lax" is similar to "standard" with the exception that ARP/DHCPv4/DHCPv6/ICMPv4/ICMPv6 is allowed by default. This mode is useful when using Kubevirt and VMs with IPs configured through OVN DHCP.</td>
		</tr>
	</tbody>
</table>
<h3>Network parameters of the CNI</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>networking</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>General configuration of the network created by fabric.</td>
		</tr>
		<tr>
			<td>networking.defaultVpcName</td>
			<td>string</td>
			<td><pre lang="json">
"ovn-cluster"
</pre>
</td>
			<td>Name of the default VPC once it is generated in the cluster. Pods in the default subnet live in this VPC.</td>
		</tr>
		<tr>
			<td>networking.enableCompact</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable periodic compaction of the OVN NB/SB databases.</td>
		</tr>
		<tr>
			<td>networking.enableEcmp</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable ECMP routes for centralized subnets.</td>
		</tr>
		<tr>
			<td>networking.enableMetrics</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable listening on the metrics endpoint for the CNI daemons.</td>
		</tr>
		<tr>
			<td>networking.enableSsl</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Deploy the CNI with SSL encryption in between components.</td>
		</tr>
		<tr>
			<td>networking.exchangeLinkName</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Exchange the link names of the OVS bridge and the provider NIC in the default provider network.</td>
		</tr>
		<tr>
			<td>networking.excludeIps</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>IPs to exclude from IPAM in the default subnet.</td>
		</tr>
		<tr>
			<td>networking.join</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration of the "join" subnet, used by the nodes to contact (join) the pods in the default subnet. If .networking.stack is set to IPv4, only the .v4 key is used. If .networking.stack is set to IPv6, only the .v6 key is used. If .networking.stack is set to Dual, both keys are used.</td>
		</tr>
		<tr>
			<td>networking.join.cidr</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>CIDR used by the join subnet.</td>
		</tr>
		<tr>
			<td>networking.join.cidr.v4</td>
			<td>string</td>
			<td><pre lang="json">
"100.64.0.0/16"
</pre>
</td>
			<td>IPv4 CIDR.</td>
		</tr>
		<tr>
			<td>networking.join.cidr.v6</td>
			<td>string</td>
			<td><pre lang="json">
"fd00:100:64::/112"
</pre>
</td>
			<td>IPv6 CIDR.</td>
		</tr>
		<tr>
			<td>networking.join.subnetName</td>
			<td>string</td>
			<td><pre lang="json">
"join"
</pre>
</td>
			<td>Name of the join subnet once it gets generated in the cluster.</td>
		</tr>
		<tr>
			<td>networking.kubeOvnTlsRotationInterval</td>
			<td>string</td>
			<td><pre lang="json">
"8760h"
</pre>
</td>
			<td>How often fabric-controller checks fabric-tls for renewal. Set to 0 to disable.</td>
		</tr>
		<tr>
			<td>networking.networkType</td>
			<td>string</td>
			<td><pre lang="json">
"geneve"
</pre>
</td>
			<td>Network type can be "geneve" or "vlan".</td>
		</tr>
		<tr>
			<td>networking.nodeLocalDnsIp</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Comma-separated string of NodeLocal DNS IP addresses.</td>
		</tr>
		<tr>
			<td>networking.podNicType</td>
			<td>string</td>
			<td><pre lang="json">
"veth-pair"
</pre>
</td>
			<td>NIC type used on pods to connect them to the CNI.</td>
		</tr>
		<tr>
			<td>networking.pods</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for the default pod subnet. If .networking.stack is set to IPv4, only the .v4 key is used. If .networking.stack is set to IPv6, only the .v6 key is used. If .networking.stack is set to Dual, both keys are used.</td>
		</tr>
		<tr>
			<td>networking.pods.cidr</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>CIDR used by the pods subnet.</td>
		</tr>
		<tr>
			<td>networking.pods.cidr.v4</td>
			<td>string</td>
			<td><pre lang="json">
"10.16.0.0/16"
</pre>
</td>
			<td>IPv4 CIDR.</td>
		</tr>
		<tr>
			<td>networking.pods.cidr.v6</td>
			<td>string</td>
			<td><pre lang="json">
"fd00:10:16::/112"
</pre>
</td>
			<td>IPv6 CIDR.</td>
		</tr>
		<tr>
			<td>networking.pods.enableGatewayChecks</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Enable default gateway checks.</td>
		</tr>
		<tr>
			<td>networking.pods.enableLogicalGateways</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable logical gateways.</td>
		</tr>
		<tr>
			<td>networking.pods.gateways</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Gateways used in the pod subnet. Leave them empty to use the first address of each pod CIDR, which is what a custom .networking.pods.cidr needs. The controller refuses to start with a gateway outside the pod CIDR.</td>
		</tr>
		<tr>
			<td>networking.pods.gateways.v4</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>IPv4 gateway. Empty uses the first address of the IPv4 pod CIDR.</td>
		</tr>
		<tr>
			<td>networking.pods.gateways.v6</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>IPv6 gateway. Empty uses the first address of the IPv6 pod CIDR.</td>
		</tr>
		<tr>
			<td>networking.pods.mtu</td>
			<td>int</td>
			<td><pre lang="json">
0
</pre>
</td>
			<td>MTU of the subnet. If set to 0, the MTU is auto-detected.</td>
		</tr>
		<tr>
			<td>networking.pods.subnetName</td>
			<td>string</td>
			<td><pre lang="json">
"ovn-default"
</pre>
</td>
			<td>Name of the pod subnet once it gets generated in the cluster.</td>
		</tr>
		<tr>
			<td>networking.services</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for the service subnet. If .networking.stack is set to IPv4, only the .v4 key is used. If .networking.stack is set to IPv6, only the .v6 key is used. If .networking.stack is set to Dual, both keys are used.</td>
		</tr>
		<tr>
			<td>networking.services.cidr</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>CIDR used by the service subnet.</td>
		</tr>
		<tr>
			<td>networking.services.cidr.v4</td>
			<td>string</td>
			<td><pre lang="json">
"10.96.0.0/12"
</pre>
</td>
			<td>IPv4 CIDR.</td>
		</tr>
		<tr>
			<td>networking.services.cidr.v6</td>
			<td>string</td>
			<td><pre lang="json">
"fd00:10:96::/112"
</pre>
</td>
			<td>IPv6 CIDR.</td>
		</tr>
		<tr>
			<td>networking.skipConntrackDstCidrs</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Comma-separated list of destination IP CIDRs that should skip conntrack processing.</td>
		</tr>
		<tr>
			<td>networking.stack</td>
			<td>string</td>
			<td><pre lang="json">
"IPv4"
</pre>
</td>
			<td>Protocol(s) used by fabric to allocate IPs to pods and services. Can be either IPv4, IPv6 or Dual.</td>
		</tr>
		<tr>
			<td>networking.tlsCipherSuites</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Go TLS cipher suite names. OVN DB server only supports suites mapped by dist/images/ovn-db-ssl-options.sh.</td>
		</tr>
		<tr>
			<td>networking.tlsMaxVersion</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Maximum TLS version for OVN NB/SB database server and fabric secure-serving endpoints. Supported values: TLS10, TLS11, TLS12, TLS13. Empty uses the component default. The OVN database servers use TLS 1.2 or later and do not support a maximum below TLS12.</td>
		</tr>
		<tr>
			<td>networking.tlsMinVersion</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Minimum TLS version for OVN NB/SB database server and fabric secure-serving endpoints. Supported values: TLS10, TLS11, TLS12, TLS13. Empty uses the component default.</td>
		</tr>
		<tr>
			<td>networking.tunnelBfd</td>
			<td>object</td>
			<td><pre lang="json">
{
  "minRx": 0,
  "minTx": 0,
  "mult": 0
}
</pre>
</td>
			<td>BFD timers of the tunnel interfaces between the chassis, which detect a dead gateway chassis (NB_Global bfd-min-rx, bfd-min-tx and bfd-mult). 0 keeps the OVS default (min_rx 1000 ms, min_tx 100 ms, mult 3: about 3 s). Detection takes about mult times the larger of min_rx and the min_tx of the peer.</td>
		</tr>
		<tr>
			<td>networking.tunnelType</td>
			<td>string</td>
			<td><pre lang="json">
"geneve"
</pre>
</td>
			<td>Tunnel type can be "geneve" or "vxlan".</td>
		</tr>
		<tr>
			<td>networking.vlan</td>
			<td>object</td>
			<td><pre lang="json">
{
  "id": "100",
  "interfaceName": "",
  "name": "ovn-vlan",
  "providerName": "provider"
}
</pre>
</td>
			<td>Configuration if we're running on top of a VLAN.</td>
		</tr>
	</tbody>
</table>
<h3>OVS/OVN daemons configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>ovsOvn</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for ovs-ovn, the Open vSwitch/Open Virtual Network daemons.</td>
		</tr>
		<tr>
			<td>ovsOvn.affinity</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Affinity for ovs-ovn pods.</td>
		</tr>
		<tr>
			<td>ovsOvn.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level ovs-ovn objects (resources under templates/ovs-ovn)</td>
		</tr>
		<tr>
			<td>ovsOvn.disableModulesManagement</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Disable auto-loading of kernel modules by OVS. If this is disabled, you will have to enable the Open vSwitch kernel module yourself.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>DPDK-hybrid support for OVS. See the upstream Kube-OVN documentation: https://kubeovn.github.io/docs/v1.12.x/en/advance/dpdk/</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.affinity</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Affinity for the ovs-ovn-dpdk DaemonSet.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enables DPDK-hybrid support on OVS.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for ovs-ovn-dpdk. Empty fields fall back to the global fabric image and the DPDK tag below.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.ovsOvn.dpdkHybrid.tag`.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.nodeSelector</td>
			<td>object</td>
			<td><pre lang="json">
{
  "fabric.cloudyfolks.io/ovs_dp_type": "userspace",
  "kubernetes.io/os": "linux"
}
</pre>
</td>
			<td>Node selector to restrict the deployment of DPDK-hybrid OVS to specific nodes.</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "2",
    "ephemeral-storage": "1Gi",
    "hugepages-2Mi": "1Gi",
    "memory": "1000Mi"
  },
  "requests": {
    "cpu": "200m",
    "memory": "200Mi"
  }
}
</pre>
</td>
			<td>ovs-ovn resource limits & requests when DPDK-hybrid is enabled. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>ovsOvn.dpdkHybrid.tag</td>
			<td>string</td>
			<td><pre lang="json">
"v2.0.0-rc.1"
</pre>
</td>
			<td>DPDK image tag.</td>
		</tr>
		<tr>
			<td>ovsOvn.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to ovs-ovn pods.</td>
		</tr>
		<tr>
			<td>ovsOvn.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for ovs-ovn. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>ovsOvn.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>ovsOvn.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>ovsOvn.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>ovsOvn.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>ovsOvn.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level ovs-ovn objects (resources under templates/ovs-ovn)</td>
		</tr>
		<tr>
			<td>ovsOvn.nodeSelector</td>
			<td>object</td>
			<td><pre lang="json">
{
  "kubernetes.io/os": "linux"
}
</pre>
</td>
			<td>Node selector to restrict the deployment of ovs-ovn to specific nodes.</td>
		</tr>
		<tr>
			<td>ovsOvn.ovnDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/etc/origin/ovn"
</pre>
</td>
			<td>Directory on the node where Open Virtual Network (OVN) lives.</td>
		</tr>
		<tr>
			<td>ovsOvn.ovnRemoteOpenflowInterval</td>
			<td>int</td>
			<td><pre lang="json">
180
</pre>
</td>
			<td>Inactivity probe interval, in seconds, between ovn-controller and OVS (external-ids:ovn-openflow-probe-interval).</td>
		</tr>
		<tr>
			<td>ovsOvn.ovnRemoteProbeInterval</td>
			<td>int</td>
			<td><pre lang="json">
10000
</pre>
</td>
			<td>Inactivity probe interval, in milliseconds, between ovn-controller and the OVN SB database (external-ids:ovn-remote-probe-interval).</td>
		</tr>
		<tr>
			<td>ovsOvn.ovsDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/etc/origin/openvswitch"
</pre>
</td>
			<td>Directory on the node where Open vSwitch (OVS) lives.</td>
		</tr>
		<tr>
			<td>ovsOvn.ovsIpsecKeysDirectory</td>
			<td>string</td>
			<td><pre lang="json">
"/etc/origin/ovs_ipsec_keys"
</pre>
</td>
			<td>Directory on the node where Open vSwitch (OVS) IPSEC keys live.</td>
		</tr>
		<tr>
			<td>ovsOvn.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to ovs-ovn pods.</td>
		</tr>
		<tr>
			<td>ovsOvn.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to ovs-ovn pods.</td>
		</tr>
		<tr>
			<td>ovsOvn.probeInterval</td>
			<td>int</td>
			<td><pre lang="json">
180000
</pre>
</td>
			<td>Inactivity probe interval, in milliseconds, for OVN NB/SB database connections.</td>
		</tr>
		<tr>
			<td>ovsOvn.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "2",
    "ephemeral-storage": "1Gi",
    "memory": "1000Mi"
  },
  "requests": {
    "cpu": "200m",
    "memory": "200Mi"
  }
}
</pre>
</td>
			<td>ovs-ovn resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>ovsOvn.updateStrategy</td>
			<td>object</td>
			<td><pre lang="json">
{
  "maxSurge": 1,
  "maxUnavailable": 0,
  "type": "RollingUpdate"
}
</pre>
</td>
			<td>ovs-ovn DaemonSet update strategy. ref: https://kubernetes.io/docs/tasks/manage-daemon/update-daemon-set/#daemonset-update-strategy</td>
		</tr>
		<tr>
			<td>ovsOvn.upgrade</td>
			<td>object</td>
			<td><pre lang="json">
{
  "enabled": true,
  "versionCompatibility": "26.03"
}
</pre>
</td>
			<td>Upgrade logic for OVS/OVN.</td>
		</tr>
		<tr>
			<td>ovsOvn.upgrade.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
true
</pre>
</td>
			<td>Upgrade the node agents before ovn-central and fabric-controller: pause both Deployments in an upgrade and run the pre-upgrade and post-upgrade hooks that resume them. Has no effect with central.hcp.enabled.</td>
		</tr>
		<tr>
			<td>ovsOvn.upgrade.versionCompatibility</td>
			<td>string</td>
			<td><pre lang="json">
"26.03"
</pre>
</td>
			<td>Value propagated to ovn-central to handle OVS/OVN compatibility with fabric. This value must be updated for each new OVN version.</td>
		</tr>
	</tbody>
</table>
<h3>Performance configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>performance</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Performance tuning parameters.</td>
		</tr>
		<tr>
			<td>performance.gcInterval</td>
			<td>int</td>
			<td><pre lang="json">
360
</pre>
</td>
			<td>Interval, in seconds, between garbage collection runs of fabric-controller. Set to 0 to disable garbage collection.</td>
		</tr>
		<tr>
			<td>performance.inspectInterval</td>
			<td>int</td>
			<td><pre lang="json">
20
</pre>
</td>
			<td>Interval, in seconds, between inspection runs of fabric-controller.</td>
		</tr>
		<tr>
			<td>performance.ovsVsctlConcurrency</td>
			<td>int</td>
			<td><pre lang="json">
100
</pre>
</td>
			<td>Maximum number of concurrent ovs-vsctl calls made by the agent.</td>
		</tr>
	</tbody>
</table>
<h3>Ping daemon configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>pinger</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration for fabric-pinger, the agent monitoring and returning metrics for OVS/external connectivity.</td>
		</tr>
		<tr>
			<td>pinger.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level fabric-pinger objects (resources under templates/pinger)</td>
		</tr>
		<tr>
			<td>pinger.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to fabric-pinger pods.</td>
		</tr>
		<tr>
			<td>pinger.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for fabric-pinger. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>pinger.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>pinger.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>pinger.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>pinger.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>pinger.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level fabric-pinger objects (resources under templates/pinger)</td>
		</tr>
		<tr>
			<td>pinger.metrics</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>fabric-pinger metrics configuration.</td>
		</tr>
		<tr>
			<td>pinger.metrics.port</td>
			<td>int</td>
			<td><pre lang="json">
8080
</pre>
</td>
			<td>Configure the port on which the fabric-monitor service will serve metrics.</td>
		</tr>
		<tr>
			<td>pinger.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to fabric-pinger pods.</td>
		</tr>
		<tr>
			<td>pinger.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to fabric-pinger pods.</td>
		</tr>
		<tr>
			<td>pinger.resources</td>
			<td>object</td>
			<td><pre lang="json">
{
  "limits": {
    "cpu": "200m",
    "ephemeral-storage": "1Gi",
    "memory": "400Mi"
  },
  "requests": {
    "cpu": "100m",
    "memory": "100Mi"
  }
}
</pre>
</td>
			<td>fabric-pinger resource limits & requests. ref: https://kubernetes.io/docs/concepts/configuration/manage-resources-containers/</td>
		</tr>
		<tr>
			<td>pinger.serviceMonitor</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Ping daemon serviceMonitor configuration.</td>
		</tr>
		<tr>
			<td>pinger.serviceMonitor.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the ServiceMonitor for the pinger.</td>
		</tr>
		<tr>
			<td>pinger.targets</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Remote targets used by the pinger daemon to determine if the CNI works and has external connectivity.</td>
		</tr>
		<tr>
			<td>pinger.targets.externalAddresses</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Raw IPv4/6 on which to issue pings.</td>
		</tr>
		<tr>
			<td>pinger.targets.externalAddresses.v4</td>
			<td>string</td>
			<td><pre lang="json">
"1.1.1.1"
</pre>
</td>
			<td>IPv4 address.</td>
		</tr>
		<tr>
			<td>pinger.targets.externalAddresses.v6</td>
			<td>string</td>
			<td><pre lang="json">
"2606:4700:4700::1111"
</pre>
</td>
			<td>IPv6 address.</td>
		</tr>
		<tr>
			<td>pinger.targets.externalDomain</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Domains to resolve and to ping. Make sure the v6 domain resolves both A and AAAA records, while the v4 only resolves A records.</td>
		</tr>
		<tr>
			<td>pinger.targets.externalDomain.v4</td>
			<td>string</td>
			<td><pre lang="json">
"fabric.io."
</pre>
</td>
			<td>Domain name resolving to an IPv4 only (A record)</td>
		</tr>
		<tr>
			<td>pinger.targets.externalDomain.v6</td>
			<td>string</td>
			<td><pre lang="json">
"google.com."
</pre>
</td>
			<td>Domain name resolving to an IPv6 and IPv4 only (A/AAAA record)</td>
		</tr>
	</tbody>
</table>
<h3>PrometheusRule configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>prometheusRule</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration of the PrometheusRule shipping baseline fabric alerts. Requires prometheus-operator CRDs to be installed in the cluster.  Prerequisite: most bundled rules query metrics exposed by the controller, the OVN monitor, the pinger and the agent. Scrape-dependent alerts only fire when those metrics are actually being scraped, which means **either**:   1. enabling the matching ServiceMonitors shipped by this chart      (`controller.serviceMonitor.enabled`, `monitor.serviceMonitor.enabled`,      `pinger.serviceMonitor.enabled`, `agent.serviceMonitor.enabled`), **or**   2. configuring an external scrape (PodMonitor, custom scrape config, etc.)      that produces samples for the same job/metric labels.  When neither is true, scrape-dependent alerts stay inactive. Note however that `absent()`-style alerts (e.g. KubeOvnControllerAbsent) still fire in that configuration, because "no target" is precisely what they report. If you want to skip them until scraping is wired up, silence/inhibit them in Alertmanager or leave `prometheusRule.enabled` off.</td>
		</tr>
		<tr>
			<td>prometheusRule.additionalGroups</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra rule groups appended to the bundled groups. Each item must follow the PrometheusRule `spec.groups[]` schema.</td>
		</tr>
		<tr>
			<td>prometheusRule.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Extra annotations added to the PrometheusRule.</td>
		</tr>
		<tr>
			<td>prometheusRule.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the bundled PrometheusRule.</td>
		</tr>
		<tr>
			<td>prometheusRule.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Extra labels added to the PrometheusRule. Typically used to match the `release` selector of a kube-prometheus-stack installation.</td>
		</tr>
		<tr>
			<td>prometheusRule.namespace</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Namespace override for the PrometheusRule. Defaults to .Values.namespace when empty.</td>
		</tr>
	</tbody>
</table>
<h3>Validating webhook configuration</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
		<tr>
			<td>validatingWebhook</td>
			<td>object</td>
			<td><pre lang="">
"{}"
</pre>
</td>
			<td>Configuration of the validating webhook used to verify custom resources before they are pushed to Kubernetes. Make sure cert-manager is installed for the generation of certificates for the webhook. See the upstream Kube-OVN documentation: https://kubeovn.github.io/docs/stable/en/guide/webhook/</td>
		</tr>
		<tr>
			<td>validatingWebhook.annotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to all top-level fabric-webhook objects (resources under templates/webhook)</td>
		</tr>
		<tr>
			<td>validatingWebhook.enabled</td>
			<td>bool</td>
			<td><pre lang="json">
false
</pre>
</td>
			<td>Enable the deployment of the validating webhook.</td>
		</tr>
		<tr>
			<td>validatingWebhook.extraEnv</td>
			<td>list</td>
			<td><pre lang="json">
[]
</pre>
</td>
			<td>Extra environment variables to be added to fabric-webhook pods.</td>
		</tr>
		<tr>
			<td>validatingWebhook.image</td>
			<td>object</td>
			<td><pre lang="json">
{
  "pullPolicy": "",
  "registry": "",
  "repository": "",
  "tag": ""
}
</pre>
</td>
			<td>Override image settings for fabric-webhook. Empty fields fall back to the global fabric image.</td>
		</tr>
		<tr>
			<td>validatingWebhook.image.pullPolicy</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Pull policy override for this component image. Defaults to `.image.pullPolicy`.</td>
		</tr>
		<tr>
			<td>validatingWebhook.image.registry</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Registry override for this component image. This becomes the rendered image address. Defaults to `.global.registry.address`.</td>
		</tr>
		<tr>
			<td>validatingWebhook.image.repository</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Repository override for this component image. Defaults to `.global.images.fabric.repository`.</td>
		</tr>
		<tr>
			<td>validatingWebhook.image.tag</td>
			<td>string</td>
			<td><pre lang="json">
""
</pre>
</td>
			<td>Tag override for this component image. Defaults to `.global.images.fabric.tag`.</td>
		</tr>
		<tr>
			<td>validatingWebhook.labels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to all top-level fabric-webhook objects (resources under templates/webhook)</td>
		</tr>
		<tr>
			<td>validatingWebhook.podAnnotations</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Annotations to be added to fabric-webhook pods.</td>
		</tr>
		<tr>
			<td>validatingWebhook.podLabels</td>
			<td>object</td>
			<td><pre lang="json">
{}
</pre>
</td>
			<td>Labels to be added to fabric-webhook pods.</td>
		</tr>
	</tbody>
</table>

<h3>Other Values</h3>
<table>
	<thead>
		<th>Key</th>
		<th>Type</th>
		<th>Default</th>
		<th>Description</th>
	</thead>
	<tbody>
	<tr>
		<td>crds.enabled</td>
		<td>bool</td>
		<td><pre lang="json">
true
</pre>
</td>
		<td></td>
	</tr>
	</tbody>
</table>

