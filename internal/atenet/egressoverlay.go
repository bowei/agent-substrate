// Copyright 2026 The Agent Substrate Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package atenet

import (
	"fmt"
	"strings"
)

const (
	// AdditionalEgressExtprocCluster is the Envoy cluster name injected when an
	// additional external processor is configured on atenet-egress.
	AdditionalEgressExtprocCluster = "additional_egress_ext_proc"

	// EgressUpstreamCABundleDir and EgressUpstreamCABundleFile define the
	// directory mount path for a custom egress upstream CA bundle. The bundle
	// uses a directory mount because subPath mounts do not observe ConfigMap
	// updates.
	EgressUpstreamCABundleDir  = "/run/egress-upstream-ca"
	EgressUpstreamCABundleFile = "ca-bundle.pem"

	// EgressUpstreamValidationSDSKey is the ConfigMap key holding the Envoy SDS
	// validation context used by the egress forward proxy clusters.
	EgressUpstreamValidationSDSKey = "sds-egress-upstream-validation.yaml"
)

// EgressUpstreamCABundleSDS returns the Envoy filesystem SDS resource YAML
// pointing the egress upstream validation context at the mounted custom CA
// bundle directory so Envoy reloads it on kubelet rotation.
func EgressUpstreamCABundleSDS() string {
	return fmt.Sprintf(`resources:
- "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.Secret
  name: egress_upstream_validation_context
  validation_context:
    trusted_ca: { filename: %[1]s/%[2]s }
    watched_directory: { path: %[1]s }
`, EgressUpstreamCABundleDir, EgressUpstreamCABundleFile)
}

// SpliceAdditionalEgressExtproc replaces the #ATE_MITM_EXTPROC_FILTER (x2) and
// #ATE_MITM_EXTPROC_CLUSTER (x1) comment markers in raw (either the full
// atenet-egress manifest or its envoy.yaml payload) with the Envoy filter and
// cluster definitions targeting serviceSpec ("<namespace>/<service>:<port>").
func SpliceAdditionalEgressExtproc(raw []byte, serviceSpec string) ([]byte, error) {
	namespace, rest, ok := strings.Cut(serviceSpec, "/")
	if !ok || namespace == "" {
		return nil, fmt.Errorf("invalid additional egress ext_proc service %q: want <namespace>/<service>:<port>", serviceSpec)
	}
	service, port, ok := strings.Cut(rest, ":")
	if !ok || service == "" || port == "" || strings.Contains(port, ":") {
		return nil, fmt.Errorf("invalid additional egress ext_proc service %q: want <namespace>/<service>:<port>", serviceSpec)
	}

	address := fmt.Sprintf("%s.%s.svc.cluster.local", service, namespace)
	serverName := fmt.Sprintf("%s.%s.svc", service, namespace)

	filterBlock := emitAdditionalEgressExtprocFilter()
	clusterBlock := EmitAdditionalEgressExtprocCluster(address, port, serverName)

	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(lines)+64)
	filtersReplaced := 0
	clustersReplaced := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#ATE_MITM_EXTPROC_FILTER") {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			for _, fLine := range strings.Split(filterBlock, "\n") {
				if fLine == "" {
					out = append(out, "")
				} else {
					out = append(out, indent+fLine)
				}
			}
			filtersReplaced++
			continue
		}
		if strings.HasPrefix(trimmed, "#ATE_MITM_EXTPROC_CLUSTER") {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			for _, cLine := range strings.Split(clusterBlock, "\n") {
				if cLine == "" {
					out = append(out, "")
				} else {
					out = append(out, indent+cLine)
				}
			}
			clustersReplaced++
			continue
		}
		out = append(out, line)
	}

	if filtersReplaced != 2 || clustersReplaced != 1 {
		return nil, fmt.Errorf("expected 2 filter markers and 1 cluster marker, found %d and %d", filtersReplaced, clustersReplaced)
	}

	return []byte(strings.Join(out, "\n")), nil
}

func emitAdditionalEgressExtprocFilter() string {
	return `- name: envoy.filters.http.ext_proc
  typed_config:
    "@type": type.googleapis.com/envoy.extensions.filters.http.ext_proc.v3.ExternalProcessor
    grpc_service:
      envoy_grpc:
        cluster_name: additional_egress_ext_proc
      timeout: 2s
    failure_mode_allow: false
    message_timeout: 2s
    request_attributes:
    - filter_state['dev.ate.actor.identity']
    processing_mode:
      request_header_mode: SEND
      response_header_mode: SKIP
      request_body_mode: NONE
      response_body_mode: NONE
      request_trailer_mode: SKIP
      response_trailer_mode: SKIP
    mutation_rules:
      disallow_system: true
      disallow_is_error: true`
}

// EmitAdditionalEgressExtprocCluster returns the YAML list entry for the
// additional_egress_ext_proc Envoy cluster dialing address:port with mTLS
// validating serverName.
func EmitAdditionalEgressExtprocCluster(address, port, serverName string) string {
	return fmt.Sprintf(`- name: %s
  type: STRICT_DNS
  lb_policy: ROUND_ROBIN
  connect_timeout: 1s
  typed_extension_protocol_options:
    envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
      "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
      explicit_http_config:
        http2_protocol_options: {}
  transport_socket:
    name: envoy.transport_sockets.tls
    typed_config:
      "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext
      sni: %s
      common_tls_context:
        tls_params:
          tls_minimum_protocol_version: TLSv1_3
          tls_maximum_protocol_version: TLSv1_3
        tls_certificate_sds_secret_configs:
        - name: podidentity_client_cert
          sds_config:
            resource_api_version: V3
            path_config_source:
              path: /etc/envoy/sds-podidentity-cert.yaml
        combined_validation_context:
          default_validation_context:
            match_typed_subject_alt_names:
            - san_type: DNS
              matcher:
                exact: %s
          validation_context_sds_secret_config:
            name: servicedns_validation_context
            sds_config:
              resource_api_version: V3
              path_config_source:
                path: /etc/envoy/sds-servicedns-validation.yaml
  load_assignment:
    cluster_name: %s
    endpoints:
    - lb_endpoints:
      - endpoint:
          address:
            socket_address:
              address: %s
              port_value: %s`, AdditionalEgressExtprocCluster, serverName, serverName, AdditionalEgressExtprocCluster, address, port)
}
