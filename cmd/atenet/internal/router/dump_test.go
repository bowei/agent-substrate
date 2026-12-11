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

package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discoverygrpc "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"sigs.k8s.io/yaml"

	"go.ate.dev/substrate/internal/atenet"
	"go.ate.dev/substrate/internal/preview"
)

const dumpTestRepoRoot = "../../../.."

func TestDumpEnvoyConfig_AllProfiles(t *testing.T) {
	t.Parallel()
	outDir := t.TempDir()
	opts := dumpEnvoyConfigOptions{
		repoRoot:                dumpTestRepoRoot,
		all:                     true,
		format:                  dumpFormatConfigDump,
		outDir:                  outDir,
		ingressAllowedSPIFFEIDs: defaultDumpAllowedSPIFFEID,
		additionalEgressExtproc: defaultDumpAdditionalEgressExtproc,
	}
	if err := runDumpEnvoyConfig(t.Context(), opts, io.Discard); err != nil {
		t.Fatalf("runDumpEnvoyConfig --all failed: %v", err)
	}

	for _, profile := range canonicalEnvoyProfiles {
		path := filepath.Join(outDir, profile+".configdump.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading output for %s: %v", profile, err)
		}
		var doc struct {
			Configs []map[string]any `json:"configs"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("profile %s produced invalid JSON: %v", profile, err)
		}
		if len(doc.Configs) < 2 {
			t.Errorf("profile %s configs length = %d, want >= 2", profile, len(doc.Configs))
		}
		if got := doc.Configs[0]["@type"]; got != "type.googleapis.com/envoy.admin.v3.BootstrapConfigDump" {
			t.Errorf("profile %s configs[0].@type = %v, want BootstrapConfigDump", profile, got)
		}
	}

	// Verify profile-specific features materialized as expected.
	assertContains := func(profile string, wants ...string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(outDir, profile+".configdump.json"))
		if err != nil {
			t.Fatalf("reading %s: %v", profile, err)
		}
		text := string(raw)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("profile %s missing %q", profile, want)
			}
		}
	}

	assertContains(profileIngressDefault,
		"ingress_https_listener",
		"connect_terminate_tls",
		"actor_connect",
		"actor_tunnel_http1",
		"actor_tunnel_http2",
		"substrate_routes",
		"https_serving_cert",
		"opentelemetry-collector.gke-managed-otel.svc.cluster.local",
	)
	assertContains(profileIngressCache,
		"envoy_substrate_ingress_cache",
		"tunnel_watcher",
		"ate.ingress_cache",
	)
	assertContains(profileIngressLegacyOriginalDst,
		"actor_original_dst",
	)
	assertContains(profileIngressKind,
		"opentelemetry-collector.otel-system.svc",
	)
	assertContains(profileEgressDefault,
		"mitm_listener",
		"egress_forward_proxy",
		"servicedns_serving_cert",
		"actor_identity_validation_context",
		"egress_upstream_validation_context",
		"podidentity_client_cert",
		"servicedns_validation_context",
	)
	assertContains(profileEgressAdditionalExtproc,
		atenet.AdditionalEgressExtprocCluster,
		"ext-svc.ext-ns.svc.cluster.local",
	)
	assertContains(profileEgressCustomCA,
		"/run/egress-upstream-ca/ca-bundle.pem",
	)
}

func TestDumpEnvoyConfig_DeterministicAndEnvIndependent(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://should-not-leak.invalid:4317")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")

	opts := dumpEnvoyConfigOptions{
		repoRoot:                dumpTestRepoRoot,
		format:                  dumpFormatConfigDump,
		ingressAllowedSPIFFEIDs: defaultDumpAllowedSPIFFEID,
		additionalEgressExtproc: defaultDumpAdditionalEgressExtproc,
	}

	for _, profile := range []string{profileIngressDefault, profileEgressDefault} {
		first, _, err := renderEnvoyProfile(t.Context(), opts, profile)
		if err != nil {
			t.Fatalf("first render(%s): %v", profile, err)
		}
		if strings.Contains(string(first), "should-not-leak.invalid") {
			t.Fatalf("profile %s leaked ambient OTEL_EXPORTER_OTLP_ENDPOINT", profile)
		}
		for i := range 5 {
			next, _, err := renderEnvoyProfile(t.Context(), opts, profile)
			if err != nil {
				t.Fatalf("render(%s) iteration %d: %v", profile, i, err)
			}
			if !bytes.Equal(first, next) {
				t.Fatalf("profile %s output differed on iteration %d (non-deterministic)", profile, i)
			}
		}
	}
}

func TestDumpEnvoyConfig_XDSSnapshotFormat(t *testing.T) {
	t.Parallel()
	opts := dumpEnvoyConfigOptions{
		repoRoot:                dumpTestRepoRoot,
		format:                  dumpFormatXDSSnapshot,
		ingressAllowedSPIFFEIDs: defaultDumpAllowedSPIFFEID,
	}
	raw, _, err := renderEnvoyProfile(t.Context(), opts, profileIngressDefault)
	if err != nil {
		t.Fatalf("render ingress xds-snapshot: %v", err)
	}
	var doc struct {
		Listeners []map[string]any `json:"listeners"`
		Routes    []map[string]any `json:"routes"`
		Clusters  []map[string]any `json:"clusters"`
		Secrets   []map[string]any `json:"secrets"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal xds-snapshot: %v", err)
	}
	if len(doc.Listeners) == 0 || len(doc.Routes) == 0 || len(doc.Clusters) == 0 || len(doc.Secrets) == 0 {
		t.Errorf("expected non-empty listeners/routes/clusters/secrets, got %d/%d/%d/%d",
			len(doc.Listeners), len(doc.Routes), len(doc.Clusters), len(doc.Secrets))
	}
}

func TestDumpEnvoyConfig_RelaxEgressAdminConfigDump(t *testing.T) {
	t.Parallel()
	opts := dumpEnvoyConfigOptions{
		repoRoot:                   dumpTestRepoRoot,
		format:                     dumpFormatBootstrap,
		relaxEgressAdminConfigDump: true,
	}
	raw, sdsFiles, err := renderEnvoyProfile(t.Context(), opts, profileEgressDefault)
	if err != nil {
		t.Fatalf("render relaxed egress bootstrap: %v", err)
	}
	if len(sdsFiles) != 5 {
		t.Errorf("got %d SDS files, want 5", len(sdsFiles))
	}
	var parsed struct {
		Admin struct {
			AllowPaths []struct {
				Prefix string `json:"prefix"`
			} `json:"allow_paths"`
		} `json:"admin"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("relaxed egress bootstrap is not valid YAML: %v", err)
	}
	found := false
	for _, p := range parsed.Admin.AllowPaths {
		if p.Prefix == "/config_dump" {
			found = true
		}
	}
	if !found {
		t.Errorf("relaxed egress bootstrap missing prefix /config_dump in admin.allow_paths: %+v", parsed.Admin.AllowPaths)
	}
}

func TestRouterConfig_XdsOnlyValidation(t *testing.T) {
	t.Parallel()
	gates, err := preview.New()
	if err != nil {
		t.Fatalf("preview.New: %v", err)
	}

	valid := routerConfig{
		Mode:                         ModeIngress,
		AtenetRouter:                 string(atenetRouterEnvoy),
		XdsOnly:                      true,
		HttpsPort:                    8443,
		ConnectTLSPort:               8444,
		EnvoyCertPath:                "/nonexistent/cert.pem",
		UpstreamCredentialBundlePath: "/nonexistent/cred.pem",
		UpstreamTrustBundlePath:      "/nonexistent/trust.pem",
		UpstreamConnect:              true,
		IngressAuth: ingressAuthConfig{
			ClientCAFile:     "/nonexistent/ca.pem",
			AllowedSPIFFEIDs: []string{defaultDumpAllowedSPIFFEID},
		},
		Gates: gates,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid --xds-only config failed validation: %v", err)
	}

	egressCfg := valid
	egressCfg.Mode = ModeEgress
	if err := egressCfg.validate(); err == nil {
		t.Error("expected error for --xds-only with --mode=egress")
	}

	agwCfg := valid
	agwCfg.AtenetRouter = string(atenetRouterAgentgateway)
	if err := agwCfg.validate(); err == nil {
		t.Error("expected error for --xds-only with --atenet-dataplane=agentgateway")
	}
}

func TestXdsOnlyServer_ServesWithoutClusterOrDiskCAAndAnswersSotWADS(t *testing.T) {
	t.Parallel()
	gates, err := preview.New()
	if err != nil {
		t.Fatalf("preview.New: %v", err)
	}

	cfg := routerConfig{
		Mode:                         ModeIngress,
		AtenetRouter:                 string(atenetRouterEnvoy),
		XdsOnly:                      true,
		XdsPort:                      0,
		ExtprocPort:                  50051,
		ExtprocAddr:                  "127.0.0.1",
		HttpsPort:                    8443,
		ConnectTLSPort:               8444,
		EnvoyCertPath:                "/nonexistent/servicedns.pem",
		UpstreamCredentialBundlePath: "/nonexistent/podidentity.pem",
		UpstreamTrustBundlePath:      "/nonexistent/podidentity-ca.pem",
		UpstreamConnect:              true,
		IngressAuth: ingressAuthConfig{
			ClientCAFile:     "/nonexistent/client-ca.pem",
			AllowedSPIFFEIDs: []string{defaultDumpAllowedSPIFFEID},
		},
		Gates: gates,
	}

	srv, err := NewRouterServer(cfg)
	if err != nil {
		t.Fatalf("NewRouterServer(--xds-only) failed without kubeconfig: %v", err)
	}
	if srv.clientset != nil {
		t.Fatal("expected nil Kubernetes clientset in --xds-only mode")
	}

	xdsSrv, err := srv.newEnvoyXdsServer(t.Context(), cfg.ParkedRequest.Normalized(), 1.0)
	if err != nil {
		t.Fatalf("newEnvoyXdsServer(--xds-only) failed without on-disk CA file: %v", err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() { _ = xdsSrv.Serve(ctx, lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	streamCtx, streamCancel := context.WithTimeout(ctx, 5*time.Second)
	t.Cleanup(streamCancel)
	stream, err := discoverygrpc.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(streamCtx)
	if err != nil {
		t.Fatalf("StreamAggregatedResources: %v", err)
	}

	node := &corev3.Node{Id: NodeID}
	for _, typeURL := range []string{resourcev3.ClusterType, resourcev3.ListenerType} {
		if err := stream.Send(&discoverygrpc.DiscoveryRequest{Node: node, TypeUrl: typeURL}); err != nil {
			t.Fatalf("send %s: %v", typeURL, err)
		}
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv %s: %v", typeURL, err)
		}
		if len(resp.GetResources()) == 0 {
			t.Errorf("empty %s response", typeURL)
		}
	}
}
