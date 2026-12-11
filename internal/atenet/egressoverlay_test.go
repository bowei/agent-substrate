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
	"strings"
	"testing"
)

func TestSpliceAdditionalEgressExtproc(t *testing.T) {
	sample := strings.Join([]string{
		"http_filters:",
		"  #ATE_MITM_EXTPROC_FILTER -- leg 1",
		"  #ATE_MITM_EXTPROC_FILTER -- leg 2",
		"clusters:",
		"  #ATE_MITM_EXTPROC_CLUSTER -- cluster",
	}, "\n")

	out, err := SpliceAdditionalEgressExtproc([]byte(sample), "ext-ns/ext-svc:50051")
	if err != nil {
		t.Fatalf("SpliceAdditionalEgressExtproc failed: %v", err)
	}
	got := string(out)
	for _, want := range []string{
		"cluster_name: additional_egress_ext_proc",
		"address: ext-svc.ext-ns.svc.cluster.local",
		"port_value: 50051",
		"sni: ext-svc.ext-ns.svc",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("spliced output missing %q", want)
		}
	}
	if strings.Contains(got, "#ATE_MITM_EXTPROC") {
		t.Errorf("spliced output still contains marker:\n%s", got)
	}
}

func TestSpliceAdditionalEgressExtproc_InvalidInputs(t *testing.T) {
	validSample := "#ATE_MITM_EXTPROC_FILTER\n#ATE_MITM_EXTPROC_FILTER\n#ATE_MITM_EXTPROC_CLUSTER\n"
	for _, tc := range []struct {
		name string
		raw  string
		spec string
	}{
		{name: "missing slash", raw: validSample, spec: "svc:443"},
		{name: "missing port", raw: validSample, spec: "ns/svc"},
		{name: "missing markers", raw: "no markers here", spec: "ns/svc:443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := SpliceAdditionalEgressExtproc([]byte(tc.raw), tc.spec); err == nil {
				t.Errorf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestEgressUpstreamCABundleSDS(t *testing.T) {
	got := EgressUpstreamCABundleSDS()
	for _, want := range []string{
		"name: egress_upstream_validation_context",
		"trusted_ca: { filename: /run/egress-upstream-ca/ca-bundle.pem }",
		"watched_directory: { path: /run/egress-upstream-ca }",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("EgressUpstreamCABundleSDS() missing %q:\n%s", want, got)
		}
	}
}
