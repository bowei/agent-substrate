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
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	yamlv3 "gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"go.ate.dev/substrate/internal/atenet"
	"go.ate.dev/substrate/internal/preview"
	"go.ate.dev/substrate/internal/serverboot"
)

const (
	defaultDumpAllowedSPIFFEID         = "spiffe://cluster.local/ns/ate-system/sa/atenet-client"
	defaultDumpAdditionalEgressExtproc = "ext-ns/ext-svc:50051"

	dumpFormatConfigDump  = "config-dump"
	dumpFormatXDSSnapshot = "xds-snapshot"
	dumpFormatBootstrap   = "bootstrap"
	dumpFormatRouterArgs  = "router-args"

	dumpVersionInfo = "dump"
)

const (
	profileIngressDefault           = "ingress-default"
	profileIngressCache             = "ingress-cache"
	profileIngressLegacyOriginalDst = "ingress-legacy-original-dst"
	profileIngressKind              = "ingress-kind"
	profileEgressDefault            = "egress-default"
	profileEgressAdditionalExtproc  = "egress-additional-extproc"
	profileEgressCustomCA           = "egress-custom-ca"
)

var canonicalEnvoyProfiles = []string{
	profileIngressDefault,
	profileIngressCache,
	profileIngressLegacyOriginalDst,
	profileIngressKind,
	profileEgressDefault,
	profileEgressAdditionalExtproc,
	profileEgressCustomCA,
}

type dumpEnvoyConfigOptions struct {
	repoRoot                   string
	profiles                   []string
	all                        bool
	listProfiles               bool
	format                     string
	output                     string
	outDir                     string
	writeSDSDir                string
	routerArgs                 []string
	ingressAllowedSPIFFEIDs    string
	additionalEgressExtproc    string
	relaxEgressAdminConfigDump bool
	extraGates                 *preview.Gates
}

// NewDumpEnvoyConfigCmd returns the dump-envoy-config subcommand for offline,
// deterministic rendering of Substrate's ingress and egress Envoy configs into
// formats consumable by github.com/bowei/envoy-ll (ell) and local Envoy runs.
func NewDumpEnvoyConfigCmd(gates func() *preview.Gates) *cobra.Command {
	opts := dumpEnvoyConfigOptions{
		repoRoot:                ".",
		format:                  dumpFormatConfigDump,
		ingressAllowedSPIFFEIDs: defaultDumpAllowedSPIFFEID,
		additionalEgressExtproc: defaultDumpAdditionalEgressExtproc,
	}

	cmd := &cobra.Command{
		Use:   "dump-envoy-config",
		Short: "Render Substrate ingress and egress Envoy configurations offline without a cluster",
		Long: "Render Substrate's effective ingress (bootstrap + dynamic xDS) and egress " +
			"(bootstrap + overlays + filesystem SDS) Envoy configurations deterministically " +
			"without requiring Kubernetes, ateapi, or on-disk certificates.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if gates != nil {
				opts.extraGates = gates()
			}
			return runDumpEnvoyConfig(cmd.Context(), opts, cmd.OutOrStdout())
		},
	}

	fs := cmd.Flags()
	fs.StringVar(&opts.repoRoot, "repo", opts.repoRoot, "Path to the Substrate repository root containing manifests/ate-install")
	fs.StringSliceVar(&opts.profiles, "profile", nil, "Profile(s) to render (repeatable; use --list-profiles to see all)")
	fs.BoolVar(&opts.all, "all", false, "Render all canonical ingress and egress profiles into --out-dir")
	fs.BoolVar(&opts.listProfiles, "list-profiles", false, "Print supported profile names and exit")
	fs.StringVar(&opts.format, "format", opts.format, "Output format: config-dump, xds-snapshot (ingress only), bootstrap, or router-args (ingress only)")
	fs.StringVarP(&opts.output, "output", "o", "", "Output file path (single-profile mode; defaults to stdout)")
	fs.StringVar(&opts.outDir, "out-dir", "", "Output directory when rendering multiple profiles or --all")
	fs.StringVar(&opts.writeSDSDir, "write-sds-dir", "", "Optional directory to also write extracted egress sds-*.yaml files (single egress profile only)")
	fs.StringArrayVar(&opts.routerArgs, "router-arg", nil, "Extra atenet router flag appended to manifest args for ingress profiles (repeatable)")
	fs.StringVar(&opts.ingressAllowedSPIFFEIDs, "ingress-allowed-spiffe-ids", opts.ingressAllowedSPIFFEIDs, "Comma-separated SPIFFE IDs injected for ingress profiles (mirrors ate-setup)")
	fs.StringVar(&opts.additionalEgressExtproc, "additional-egress-extproc", opts.additionalEgressExtproc, "Service spec (<ns>/<svc>:<port>) spliced for egress-additional-extproc")
	fs.BoolVar(&opts.relaxEgressAdminConfigDump, "relax-egress-admin-config-dump", false, "Append /config_dump to egress admin.allow_paths for local live-Envoy inspection only")
	return cmd
}

func runDumpEnvoyConfig(ctx context.Context, opts dumpEnvoyConfigOptions, stdout io.Writer) error {
	if opts.listProfiles {
		for _, p := range canonicalEnvoyProfiles {
			if _, err := fmt.Fprintln(stdout, p); err != nil {
				return err
			}
		}
		return nil
	}

	switch opts.format {
	case dumpFormatConfigDump, dumpFormatXDSSnapshot, dumpFormatBootstrap, dumpFormatRouterArgs:
	default:
		return fmt.Errorf("unsupported --format %q: want %q, %q, %q, or %q",
			opts.format, dumpFormatConfigDump, dumpFormatXDSSnapshot, dumpFormatBootstrap, dumpFormatRouterArgs)
	}

	profiles := opts.profiles
	if opts.all {
		if len(profiles) > 0 {
			return errors.New("--all and --profile are mutually exclusive")
		}
		profiles = canonicalEnvoyProfiles
	}
	if len(profiles) == 0 {
		return errors.New("specify --profile <name> or --all (use --list-profiles to list available profiles)")
	}
	for _, p := range profiles {
		if !slices.Contains(canonicalEnvoyProfiles, p) {
			return fmt.Errorf("unknown profile %q (supported: %s)", p, strings.Join(canonicalEnvoyProfiles, ", "))
		}
	}

	if len(profiles) > 1 || opts.outDir != "" {
		if opts.outDir == "" {
			return errors.New("--out-dir is required when rendering multiple profiles")
		}
		if opts.output != "" {
			return errors.New("-o/--output cannot be combined with --out-dir or multiple profiles")
		}
		if opts.writeSDSDir != "" {
			return errors.New("--write-sds-dir can only be used with a single profile")
		}
		if err := os.MkdirAll(opts.outDir, 0o755); err != nil {
			return fmt.Errorf("creating --out-dir %s: %w", opts.outDir, err)
		}
		ext := outputExtensionForFormat(opts.format)
		for _, p := range profiles {
			data, _, err := renderEnvoyProfile(ctx, opts, p)
			if err != nil {
				return fmt.Errorf("rendering profile %q: %w", p, err)
			}
			dest := filepath.Join(opts.outDir, p+ext)
			if err := os.WriteFile(dest, data, 0o644); err != nil {
				return fmt.Errorf("writing %s: %w", dest, err)
			}
		}
		return nil
	}

	data, sdsFiles, err := renderEnvoyProfile(ctx, opts, profiles[0])
	if err != nil {
		return fmt.Errorf("rendering profile %q: %w", profiles[0], err)
	}
	if opts.writeSDSDir != "" {
		if err := os.MkdirAll(opts.writeSDSDir, 0o755); err != nil {
			return fmt.Errorf("creating --write-sds-dir %s: %w", opts.writeSDSDir, err)
		}
		for _, name := range slices.Sorted(maps.Keys(sdsFiles)) {
			dest := filepath.Join(opts.writeSDSDir, name)
			if err := os.WriteFile(dest, []byte(sdsFiles[name]), 0o644); err != nil {
				return fmt.Errorf("writing SDS file %s: %w", dest, err)
			}
		}
	}

	if opts.output != "" {
		if err := os.MkdirAll(filepath.Dir(opts.output), 0o755); err != nil {
			return fmt.Errorf("creating parent directory for %s: %w", opts.output, err)
		}
		return os.WriteFile(opts.output, data, 0o644)
	}
	_, err = stdout.Write(data)
	return err
}

func outputExtensionForFormat(format string) string {
	switch format {
	case dumpFormatConfigDump:
		return ".configdump.json"
	case dumpFormatXDSSnapshot:
		return ".xds-snapshot.json"
	case dumpFormatBootstrap:
		return ".bootstrap.yaml"
	case dumpFormatRouterArgs:
		return ".args.txt"
	default:
		return ".out"
	}
}

func renderEnvoyProfile(ctx context.Context, opts dumpEnvoyConfigOptions, profile string) ([]byte, map[string]string, error) {
	switch profile {
	case profileIngressDefault, profileIngressCache, profileIngressLegacyOriginalDst, profileIngressKind:
		data, err := renderIngressProfile(ctx, opts, profile)
		return data, nil, err
	case profileEgressDefault, profileEgressAdditionalExtproc, profileEgressCustomCA:
		return renderEgressProfile(opts, profile)
	default:
		return nil, nil, fmt.Errorf("unknown profile %q", profile)
	}
}

func renderIngressProfile(ctx context.Context, opts dumpEnvoyConfigOptions, profile string) ([]byte, error) {
	routerManifest := filepath.Join(opts.repoRoot, "manifests", "ate-install", "atenet-router.yaml")
	rawRouter, err := os.ReadFile(routerManifest)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", routerManifest, err)
	}

	var envoyCM corev1.ConfigMap
	if err := decodeManifestObject(rawRouter, "ConfigMap", "atenet-router-envoy-config", &envoyCM); err != nil {
		return nil, fmt.Errorf("%s: %w", routerManifest, err)
	}
	bootstrapYAML, ok := envoyCM.Data["envoy.yaml"]
	if !ok {
		return nil, fmt.Errorf("%s: ConfigMap atenet-router-envoy-config has no envoy.yaml key", routerManifest)
	}

	if opts.format == dumpFormatBootstrap {
		return []byte(bootstrapYAML), nil
	}

	var dep appsv1.Deployment
	if err := decodeManifestObject(rawRouter, "Deployment", "atenet-router", &dep); err != nil {
		return nil, fmt.Errorf("%s: %w", routerManifest, err)
	}
	var manifestArgs []string
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name != "atenet-router" {
			continue
		}
		if len(c.Args) == 0 || c.Args[0] != "router" {
			return nil, fmt.Errorf("%s: atenet-router container args %v do not start with 'router'", routerManifest, c.Args)
		}
		manifestArgs = append(manifestArgs, c.Args[1:]...)
		break
	}
	if len(manifestArgs) == 0 {
		return nil, fmt.Errorf("%s: Deployment atenet-router has no container named atenet-router", routerManifest)
	}

	otelPath := filepath.Join(opts.repoRoot, "manifests", "ate-install", "ate-otel-config.yaml")
	if profile == profileIngressKind {
		otelPath = filepath.Join(opts.repoRoot, "manifests", "ate-install", "kind", "ate-otel-config.yaml")
	}
	otlpEndpoint, err := loadOtlpEndpointFromConfigMap(otelPath)
	if err != nil {
		return nil, err
	}

	effectiveArgs := slices.Clone(manifestArgs)
	if opts.ingressAllowedSPIFFEIDs != "" {
		effectiveArgs = append(effectiveArgs, "--ingress-allowed-spiffe-ids="+opts.ingressAllowedSPIFFEIDs)
	}
	if profile == profileIngressLegacyOriginalDst {
		effectiveArgs = append(effectiveArgs, "--upstream-connect=false")
	}
	effectiveArgs = append(effectiveArgs, opts.routerArgs...)

	enabledGates := collectEnabledGates(opts.extraGates, profile == profileIngressCache)
	gates, err := preview.New(enabledGates...)
	if err != nil {
		return nil, fmt.Errorf("configuring preview gates: %w", err)
	}

	var cfg routerConfig
	fs := pflag.NewFlagSet("router", pflag.ContinueOnError)
	bindRouterFlags(fs, &cfg)
	// Override the ambient OTEL_EXPORTER_OTLP_ENDPOINT default from bindRouterFlags
	// with the manifest's ate-otel-config value so output is independent of the
	// caller's shell environment (explicit --router-arg still overrides it).
	cfg.OtlpCollectorAddress = otlpEndpoint
	if err := fs.Parse(effectiveArgs); err != nil {
		return nil, fmt.Errorf("parsing router flags: %w", err)
	}
	cfg.Gates = gates
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validating router config: %w", err)
	}

	if opts.format == dumpFormatRouterArgs {
		return formatRouterArgs(effectiveArgs, otlpEndpoint, enabledGates), nil
	}

	parkCfg := cfg.ParkedRequest.Normalized()
	traceSamplingPercent := serverboot.ParentRatioSampling(dataPlaneTraceRatio).RootSamplingPercent()
	xdsSrv, err := buildEnvoyXdsServer(ctx, cfg, parkCfg, traceSamplingPercent, false)
	if err != nil {
		return nil, fmt.Errorf("building ingress xDS server: %w", err)
	}
	snap, err := xdsSrv.Snapshot()
	if err != nil {
		return nil, err
	}

	switch opts.format {
	case dumpFormatXDSSnapshot:
		return marshalXDSSnapshotJSON(snap)
	case dumpFormatConfigDump:
		return marshalSyntheticConfigDump(bootstrapYAML, snap, nil)
	default:
		return nil, fmt.Errorf("unsupported ingress format %q", opts.format)
	}
}

func formatRouterArgs(args []string, otlpEndpoint string, enabledGates []string) []byte {
	var out []string
	if len(enabledGates) > 0 {
		out = append(out, "--preview="+strings.Join(enabledGates, ","))
	}
	out = append(out, "router")
	hasExplicitOTLP := slices.ContainsFunc(args, func(a string) bool {
		return a == "--otlp-collector-address" || strings.HasPrefix(a, "--otlp-collector-address=")
	})
	if !hasExplicitOTLP {
		out = append(out, "--otlp-collector-address="+otlpEndpoint)
	}
	out = append(out, args...)
	return []byte(strings.Join(out, "\n") + "\n")
}

func collectEnabledGates(extra *preview.Gates, enableIngressCache bool) []string {
	var out []string
	if extra != nil {
		for _, g := range extra.Enabled() {
			out = append(out, string(g))
		}
	}
	if enableIngressCache && !slices.Contains(out, string(preview.GateIngressCache)) {
		out = append(out, string(preview.GateIngressCache))
	}
	slices.Sort(out)
	return out
}

func loadOtlpEndpointFromConfigMap(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	var cm corev1.ConfigMap
	if err := decodeManifestObject(raw, "ConfigMap", "ate-otel-config", &cm); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return cm.Data["OTEL_EXPORTER_OTLP_ENDPOINT"], nil
}

func renderEgressProfile(opts dumpEnvoyConfigOptions, profile string) ([]byte, map[string]string, error) {
	if opts.format == dumpFormatXDSSnapshot || opts.format == dumpFormatRouterArgs {
		return nil, nil, fmt.Errorf("format %q is only supported for ingress profiles (egress has no xDS server)", opts.format)
	}

	egressManifestPath := filepath.Join(opts.repoRoot, "manifests", "ate-install", "atenet-egress.yaml")
	raw, err := os.ReadFile(egressManifestPath)
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", egressManifestPath, err)
	}

	if profile == profileEgressAdditionalExtproc {
		raw, err = atenet.SpliceAdditionalEgressExtproc(raw, opts.additionalEgressExtproc)
		if err != nil {
			return nil, nil, fmt.Errorf("splicing additional egress ext_proc into %s: %w", egressManifestPath, err)
		}
	}

	var cm corev1.ConfigMap
	if err := decodeManifestObject(raw, "ConfigMap", "atenet-egress", &cm); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", egressManifestPath, err)
	}

	if profile == profileEgressCustomCA {
		cm.Data[atenet.EgressUpstreamValidationSDSKey] = atenet.EgressUpstreamCABundleSDS()
	}

	envoyYAML, ok := cm.Data["envoy.yaml"]
	if !ok {
		return nil, nil, fmt.Errorf("%s: ConfigMap atenet-egress has no envoy.yaml key", egressManifestPath)
	}

	if opts.relaxEgressAdminConfigDump {
		envoyYAML, err = relaxEgressAdminAllowPaths(envoyYAML)
		if err != nil {
			return nil, nil, err
		}
	}

	sdsFiles := make(map[string]string)
	for k, v := range cm.Data {
		if strings.HasPrefix(k, "sds-") && strings.HasSuffix(k, ".yaml") {
			sdsFiles[k] = v
		}
	}

	switch opts.format {
	case dumpFormatBootstrap:
		return []byte(envoyYAML), sdsFiles, nil
	case dumpFormatConfigDump:
		staticSecrets, err := extractStaticSecretsFromSDSFiles(sdsFiles)
		if err != nil {
			return nil, nil, err
		}
		data, err := marshalSyntheticConfigDump(envoyYAML, nil, staticSecrets)
		return data, sdsFiles, err
	default:
		return nil, nil, fmt.Errorf("unsupported egress format %q", opts.format)
	}
}

// relaxEgressAdminAllowPaths adds `- prefix: /config_dump` to admin.allow_paths
// in the egress Envoy bootstrap for local live-Envoy inspection. Production
// manifests intentionally block /config_dump with 403.
func relaxEgressAdminAllowPaths(envoyYAML string) (string, error) {
	lines := strings.Split(envoyYAML, "\n")
	out := make([]string, 0, len(lines)+1)
	inserted := false
	for _, line := range lines {
		out = append(out, line)
		if !inserted && strings.TrimSpace(line) == "allow_paths:" {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			out = append(out, indent+"- prefix: /config_dump")
			inserted = true
		}
	}
	if !inserted {
		return "", errors.New("could not find admin allow_paths in egress envoy.yaml")
	}
	return strings.Join(out, "\n"), nil
}

type configDumpEnvelope struct {
	Configs []any `json:"configs"`
}

type bootstrapConfigDump struct {
	Type      string          `json:"@type"`
	Bootstrap json.RawMessage `json:"bootstrap"`
}

type clustersConfigDump struct {
	Type                  string                      `json:"@type"`
	DynamicActiveClusters []dynamicClusterConfigEntry `json:"dynamic_active_clusters,omitempty"`
}

type dynamicClusterConfigEntry struct {
	VersionInfo string          `json:"version_info"`
	Cluster     json.RawMessage `json:"cluster"`
}

type listenersConfigDump struct {
	Type             string                       `json:"@type"`
	DynamicListeners []dynamicListenerConfigEntry `json:"dynamic_listeners,omitempty"`
}

type dynamicListenerConfigEntry struct {
	Name        string                      `json:"name"`
	ActiveState dynamicListenerActiveStatus `json:"active_state"`
}

type dynamicListenerActiveStatus struct {
	VersionInfo string          `json:"version_info"`
	Listener    json.RawMessage `json:"listener"`
}

type routesConfigDump struct {
	Type                string                    `json:"@type"`
	DynamicRouteConfigs []dynamicRouteConfigEntry `json:"dynamic_route_configs,omitempty"`
}

type dynamicRouteConfigEntry struct {
	VersionInfo string          `json:"version_info"`
	RouteConfig json.RawMessage `json:"route_config"`
}

type secretsConfigDump struct {
	Type                 string                     `json:"@type"`
	StaticSecrets        []staticSecretConfigEntry  `json:"static_secrets,omitempty"`
	DynamicActiveSecrets []dynamicSecretConfigEntry `json:"dynamic_active_secrets,omitempty"`
}

type staticSecretConfigEntry struct {
	Name   string          `json:"name"`
	Secret json.RawMessage `json:"secret"`
}

type dynamicSecretConfigEntry struct {
	Name        string          `json:"name"`
	VersionInfo string          `json:"version_info"`
	Secret      json.RawMessage `json:"secret"`
}

func extractStaticSecretsFromSDSFiles(sdsFiles map[string]string) ([]staticSecretConfigEntry, error) {
	var entries []staticSecretConfigEntry
	for _, filename := range slices.Sorted(maps.Keys(sdsFiles)) {
		jsonBytes, err := yaml.YAMLToJSON([]byte(sdsFiles[filename]))
		if err != nil {
			return nil, fmt.Errorf("converting %s to JSON: %w", filename, err)
		}
		var doc struct {
			Resources []json.RawMessage `json:"resources"`
		}
		if err := json.Unmarshal(jsonBytes, &doc); err != nil {
			return nil, fmt.Errorf("parsing SDS file %s: %w", filename, err)
		}
		for i, res := range doc.Resources {
			var header struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(res, &header); err != nil {
				return nil, fmt.Errorf("parsing resource[%d] of %s: %w", i, filename, err)
			}
			if header.Name == "" {
				return nil, fmt.Errorf("resource[%d] of %s has empty name", i, filename)
			}
			entries = append(entries, staticSecretConfigEntry{
				Name:   header.Name,
				Secret: res,
			})
		}
	}
	slices.SortFunc(entries, func(a, b staticSecretConfigEntry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return entries, nil
}

func marshalProtoAny(msg proto.Message) (json.RawMessage, error) {
	anyMsg, err := anypb.New(msg)
	if err != nil {
		return nil, fmt.Errorf("wrapping %T in google.protobuf.Any: %w", msg, err)
	}
	raw, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(anyMsg)
	if err != nil {
		return nil, fmt.Errorf("marshaling %T to protojson: %w", msg, err)
	}
	return json.RawMessage(raw), nil
}

func marshalProtoPlain(msg proto.Message) (json.RawMessage, error) {
	raw, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshaling %T to protojson: %w", msg, err)
	}
	return json.RawMessage(raw), nil
}

func marshalSyntheticConfigDump(bootstrapYAML string, snap *cachev3.Snapshot, staticSecrets []staticSecretConfigEntry) ([]byte, error) {
	bootstrapJSON, err := yaml.YAMLToJSON([]byte(bootstrapYAML))
	if err != nil {
		return nil, fmt.Errorf("converting bootstrap YAML to JSON: %w", err)
	}

	configs := []any{
		bootstrapConfigDump{
			Type:      "type.googleapis.com/envoy.admin.v3.BootstrapConfigDump",
			Bootstrap: json.RawMessage(bootstrapJSON),
		},
	}

	var dynamicSecrets []dynamicSecretConfigEntry
	if snap != nil {
		if res := snap.GetResources(resourcev3.ClusterType); len(res) > 0 {
			var entries []dynamicClusterConfigEntry
			for _, name := range slices.Sorted(maps.Keys(res)) {
				raw, err := marshalProtoAny(res[name])
				if err != nil {
					return nil, fmt.Errorf("cluster %q: %w", name, err)
				}
				entries = append(entries, dynamicClusterConfigEntry{
					VersionInfo: dumpVersionInfo,
					Cluster:     raw,
				})
			}
			configs = append(configs, clustersConfigDump{
				Type:                  "type.googleapis.com/envoy.admin.v3.ClustersConfigDump",
				DynamicActiveClusters: entries,
			})
		}

		if res := snap.GetResources(resourcev3.ListenerType); len(res) > 0 {
			var entries []dynamicListenerConfigEntry
			for _, name := range slices.Sorted(maps.Keys(res)) {
				raw, err := marshalProtoAny(res[name])
				if err != nil {
					return nil, fmt.Errorf("listener %q: %w", name, err)
				}
				entries = append(entries, dynamicListenerConfigEntry{
					Name: name,
					ActiveState: dynamicListenerActiveStatus{
						VersionInfo: dumpVersionInfo,
						Listener:    raw,
					},
				})
			}
			configs = append(configs, listenersConfigDump{
				Type:             "type.googleapis.com/envoy.admin.v3.ListenersConfigDump",
				DynamicListeners: entries,
			})
		}

		if res := snap.GetResources(resourcev3.RouteType); len(res) > 0 {
			var entries []dynamicRouteConfigEntry
			for _, name := range slices.Sorted(maps.Keys(res)) {
				raw, err := marshalProtoAny(res[name])
				if err != nil {
					return nil, fmt.Errorf("route %q: %w", name, err)
				}
				entries = append(entries, dynamicRouteConfigEntry{
					VersionInfo: dumpVersionInfo,
					RouteConfig: raw,
				})
			}
			configs = append(configs, routesConfigDump{
				Type:                "type.googleapis.com/envoy.admin.v3.RoutesConfigDump",
				DynamicRouteConfigs: entries,
			})
		}

		if res := snap.GetResources(resourcev3.SecretType); len(res) > 0 {
			for _, name := range slices.Sorted(maps.Keys(res)) {
				raw, err := marshalProtoAny(res[name])
				if err != nil {
					return nil, fmt.Errorf("secret %q: %w", name, err)
				}
				dynamicSecrets = append(dynamicSecrets, dynamicSecretConfigEntry{
					Name:        name,
					VersionInfo: dumpVersionInfo,
					Secret:      raw,
				})
			}
		}
	}

	if len(staticSecrets) > 0 || len(dynamicSecrets) > 0 {
		configs = append(configs, secretsConfigDump{
			Type:                 "type.googleapis.com/envoy.admin.v3.SecretsConfigDump",
			StaticSecrets:        staticSecrets,
			DynamicActiveSecrets: dynamicSecrets,
		})
	}

	out, err := json.MarshalIndent(configDumpEnvelope{Configs: configs}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding synthetic ConfigDump JSON: %w", err)
	}
	return append(out, '\n'), nil
}

func marshalXDSSnapshotJSON(snap *cachev3.Snapshot) ([]byte, error) {
	type snapshotDoc struct {
		Listeners []json.RawMessage `json:"listeners,omitempty"`
		Routes    []json.RawMessage `json:"routes,omitempty"`
		Clusters  []json.RawMessage `json:"clusters,omitempty"`
		Secrets   []json.RawMessage `json:"secrets,omitempty"`
	}
	var doc snapshotDoc
	marshalBucket := func(resType resourcev3.Type) ([]json.RawMessage, error) {
		res := snap.GetResources(resType)
		if len(res) == 0 {
			return nil, nil
		}
		out := make([]json.RawMessage, 0, len(res))
		for _, name := range slices.Sorted(maps.Keys(res)) {
			raw, err := marshalProtoPlain(res[name])
			if err != nil {
				return nil, fmt.Errorf("%s %q: %w", resType, name, err)
			}
			out = append(out, raw)
		}
		return out, nil
	}

	var err error
	if doc.Listeners, err = marshalBucket(resourcev3.ListenerType); err != nil {
		return nil, err
	}
	if doc.Routes, err = marshalBucket(resourcev3.RouteType); err != nil {
		return nil, err
	}
	if doc.Clusters, err = marshalBucket(resourcev3.ClusterType); err != nil {
		return nil, err
	}
	if doc.Secrets, err = marshalBucket(resourcev3.SecretType); err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding xDS snapshot JSON: %w", err)
	}
	return append(out, '\n'), nil
}

func decodeManifestObject(raw []byte, wantKind, wantName string, into any) error {
	dec := yamlv3.NewDecoder(bytes.NewReader(raw))
	for {
		var node yamlv3.Node
		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decoding YAML document: %w", err)
		}
		if node.Kind == 0 {
			continue
		}
		docBytes, err := yamlv3.Marshal(&node)
		if err != nil {
			return fmt.Errorf("re-encoding YAML document: %w", err)
		}
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(docBytes, &head); err != nil {
			return fmt.Errorf("parsing Kubernetes object header: %w", err)
		}
		if head.Kind != wantKind || head.Metadata.Name != wantName {
			continue
		}
		if err := yaml.Unmarshal(docBytes, into); err != nil {
			return fmt.Errorf("decoding %s/%s: %w", wantKind, wantName, err)
		}
		return nil
	}
	return fmt.Errorf("manifest has no %s named %s", wantKind, wantName)
}
