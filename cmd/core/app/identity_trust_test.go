/*
Copyright 2026 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
)

const admissionPolicyAPI = "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy"

// renderChart renders the vela-core chart with values, for a cluster that serves
// ValidatingAdmissionPolicy, and returns the manifests of every template joined together.
func renderChart(values map[string]interface{}) (string, error) {
	return renderChartFor(values, append(chartutil.VersionSet{admissionPolicyAPI}, chartutil.DefaultVersionSet...))
}

// renderChartFor is renderChart for a cluster that serves apiVersions.
func renderChartFor(values map[string]interface{}, apiVersions chartutil.VersionSet) (string, error) {
	chart, err := loader.Load("../../../charts/vela-core")
	Expect(err).NotTo(HaveOccurred())
	capabilities := *chartutil.DefaultCapabilities
	capabilities.APIVersions = apiVersions
	vals, err := chartutil.ToRenderValues(chart, values,
		chartutil.ReleaseOptions{Name: "kubevela", Namespace: "vela-system", IsInstall: true}, &capabilities)
	Expect(err).NotTo(HaveOccurred())
	rendered, err := engine.Render(chart, vals)
	manifests := make([]string, 0, len(rendered))
	for _, manifest := range rendered {
		manifests = append(manifests, manifest)
	}
	return strings.Join(manifests, "\n---\n"), err
}

var _ = Describe("Authentication needs the webhook that stamps identities", func() {
	DescribeTable("at controller start",
		func(authenticate, useWebhook, workerShard, starts bool) {
			err := requireIdentityWebhook(authenticate, useWebhook, workerShard)
			if starts {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring("--use-webhook")))
			Expect(err).To(MatchError(ContainSubstring("AuthenticateApplication")))
		},
		Entry("authentication off, webhook off", false, false, false, true),
		Entry("authentication off, webhook on", false, true, false, true),
		Entry("authentication on, webhook on", true, true, false, true),
		Entry("authentication on, webhook off", true, false, false, false),
		Entry("authentication on, in a worker shard, which serves no webhook", true, false, true, true),
	)

	Describe("in the chart", func() {
		authentication := func(extra map[string]interface{}) map[string]interface{} {
			values := map[string]interface{}{"enabled": true}
			for k, v := range extra {
				values[k] = v
			}
			return values
		}

		It("refuses authentication without admission webhooks", func() {
			_, err := renderChart(map[string]interface{}{
				"authentication":    authentication(nil),
				"admissionWebhooks": map[string]interface{}{"enabled": false},
			})
			Expect(err).To(MatchError(ContainSubstring("authentication.enabled needs admissionWebhooks.enabled")))
		})

		It("renders without admission webhooks while authentication is off", func() {
			_, err := renderChart(map[string]interface{}{"admissionWebhooks": map[string]interface{}{"enabled": false}})
			Expect(err).NotTo(HaveOccurred())
		})

		It("leaves identity verification off unless asked for", func() {
			manifests, err := renderChart(map[string]interface{}{"authentication": authentication(nil)})
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).To(ContainSubstring("--feature-gates=VerifyApplicationIdentity=false"))
		})

		It("turns identity verification on when asked", func() {
			manifests, err := renderChart(map[string]interface{}{"authentication": authentication(map[string]interface{}{"verifyIdentity": true})})
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).To(ContainSubstring("--feature-gates=VerifyApplicationIdentity=true"))
		})

		It("renders with the values of a release older than these settings", func() {
			manifests, err := renderChart(map[string]interface{}{"authentication": authentication(map[string]interface{}{
				"verifyIdentity": nil, "protectIdentityKeys": nil})})
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).To(ContainSubstring("--feature-gates=VerifyApplicationIdentity=false"))
			Expect(manifests).To(ContainSubstring("kind: ValidatingAdmissionPolicy\n"), "the keys are guarded unless that is declined")
		})

		It("lets only vela-core write the identity signing keys", func() {
			manifests, err := renderChart(map[string]interface{}{"authentication": authentication(nil)})
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).To(ContainSubstring("kind: ValidatingAdmissionPolicy\n"))
			Expect(manifests).To(ContainSubstring("kind: ValidatingAdmissionPolicyBinding\n"))
			Expect(manifests).To(ContainSubstring("vela-core-identity-keys"))
			Expect(manifests).To(ContainSubstring("system:serviceaccount:vela-system:kubevela-vela-core"))
		})

		It("has no policy for the keys on a cluster that serves none", func() {
			var older chartutil.VersionSet
			for _, version := range chartutil.DefaultVersionSet {
				if version != admissionPolicyAPI {
					older = append(older, version)
				}
			}
			manifests, err := renderChartFor(map[string]interface{}{"authentication": authentication(nil)}, older)
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).NotTo(ContainSubstring("kind: ValidatingAdmissionPolicy\n"))
		})

		It("refuses identity verification on a cluster that cannot guard the keys, unless the guard is declined", func() {
			var older chartutil.VersionSet
			for _, version := range chartutil.DefaultVersionSet {
				if version != admissionPolicyAPI {
					older = append(older, version)
				}
			}
			_, err := renderChartFor(map[string]interface{}{"authentication": authentication(map[string]interface{}{"verifyIdentity": true})}, older)
			Expect(err).To(MatchError(ContainSubstring("authentication.protectIdentityKeys")))

			_, err = renderChartFor(map[string]interface{}{"authentication": authentication(map[string]interface{}{
				"verifyIdentity": true, "protectIdentityKeys": false})}, older)
			Expect(err).NotTo(HaveOccurred())
		})

		It("has no policy for the keys while authentication is off, or when it is declined", func() {
			manifests, err := renderChart(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).NotTo(ContainSubstring("kind: ValidatingAdmissionPolicy\n"))

			manifests, err = renderChart(map[string]interface{}{"authentication": authentication(map[string]interface{}{"protectIdentityKeys": false})})
			Expect(err).NotTo(HaveOccurred())
			Expect(manifests).NotTo(ContainSubstring("kind: ValidatingAdmissionPolicy\n"))
		})
	})
})
