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

package auth

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"

	"github.com/oam-dev/kubevela/pkg/features"
	"github.com/oam-dev/kubevela/pkg/oam"
)

var _ = Describe("The identity read from an Application", func() {
	gate := func(feature featuregate.Feature, on bool) {
		was := utilfeature.DefaultMutableFeatureGate.Enabled(feature)
		Expect(utilfeature.DefaultMutableFeatureGate.Set(fmt.Sprintf("%s=%t", feature, on))).To(Succeed())
		DeferCleanup(func() {
			Expect(utilfeature.DefaultMutableFeatureGate.Set(fmt.Sprintf("%s=%t", feature, was))).To(Succeed())
		})
	}
	stored := func(username, groups string) *metav1.ObjectMeta {
		return &metav1.ObjectMeta{Name: "example", Namespace: "team-a", Annotations: map[string]string{
			oam.AnnotationApplicationUsername: username,
			oam.AnnotationApplicationGroup:    groups,
		}}
	}

	BeforeEach(func() {
		withUser, pattern, defaultUser := AuthenticationWithUser, AuthenticationGroupPattern, AuthenticationDefaultUser
		AuthenticationWithUser, AuthenticationGroupPattern, AuthenticationDefaultUser = true, DefaultAuthenticateGroupPattern, "kubevela:vela-core"
		DeferCleanup(func() {
			AuthenticationWithUser, AuthenticationGroupPattern, AuthenticationDefaultUser = withUser, pattern, defaultUser
		})
	})

	Describe("with AuthenticateApplication on", func() {
		BeforeEach(func() { gate(features.AuthenticateApplication, true) })

		It("carries only the groups the webhook could have stamped", func() {
			got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a,system:masters,devs"))
			Expect(got.GetName()).To(Equal("alice"))
			Expect(got.GetGroups()).To(Equal([]string{"kubevela:team-a"}))
		})

		It("carries every group when the pattern admits every group", func() {
			AuthenticationGroupPattern = "*"
			got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a,system:masters"))
			Expect(got.GetGroups()).To(Equal([]string{"kubevela:team-a", "system:masters"}))
		})

		It("admits exactly the groups the webhook stamps for the same pattern", func() {
			AuthenticationGroupPattern = "team-*"
			groups := []string{"team-a", "my-team-b", "kubevela:team-c", "devs", "system:masters"}
			meta := &metav1.ObjectMeta{}
			SetUserInfoInAnnotation(meta, authUserInfo("alice", groups...))
			stampedGroups := GetUserInfoInAnnotation(meta).GetGroups()

			Expect(GetUserInfoInAnnotation(stored("alice", "team-a,my-team-b,kubevela:team-c,devs,system:masters")).GetGroups()).
				To(Equal(stampedGroups), "reading drops nothing the webhook keeps and keeps nothing it drops")
		})

		Describe("and VerifyApplicationIdentity on", func() {
			BeforeEach(func() {
				gate(features.VerifyApplicationIdentity, true)
				verify := VerifyIdentity
				DeferCleanup(func() { VerifyIdentity = verify })
			})

			It("is the stamped identity when the webhook's signature verifies", func() {
				VerifyIdentity = func(*metav1.ObjectMeta) bool { return true }
				got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a"))
				Expect(got.GetName()).To(Equal("alice"))
				Expect(got.GetGroups()).To(Equal([]string{"kubevela:team-a"}))
			})

			It("is the default user, without groups, when the signature does not verify", func() {
				VerifyIdentity = func(*metav1.ObjectMeta) bool { return false }
				got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a"))
				Expect(got.GetName()).To(Equal("kubevela:vela-core"))
				Expect(got.GetGroups()).To(BeEmpty())
			})

			It("is the default user when nothing can verify signatures", func() {
				VerifyIdentity = nil
				got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a"))
				Expect(got.GetName()).To(Equal("kubevela:vela-core"))
				Expect(got.GetGroups()).To(BeEmpty())
			})

			It("is reported by RecordedUser as the default user, so that checks are made against what it runs as", func() {
				VerifyIdentity = func(*metav1.ObjectMeta) bool { return false }
				author, ok := RecordedUser(stored("alice", "kubevela:team-a"))
				Expect(ok).To(BeTrue())
				Expect(author.Username).To(Equal("kubevela:vela-core"))
				Expect(author.Groups).To(BeEmpty())
			})
		})

		It("does not ask for a signature while VerifyApplicationIdentity is off", func() {
			gate(features.VerifyApplicationIdentity, false)
			verify := VerifyIdentity
			DeferCleanup(func() { VerifyIdentity = verify })
			VerifyIdentity = func(*metav1.ObjectMeta) bool { return false }
			Expect(GetUserInfoInAnnotation(stored("alice", "kubevela:team-a")).GetName()).To(Equal("alice"))
		})
	})

	It("is carried from the live Application to a copy of it, absent annotations included", func() {
		live := stored("bob", "kubevela:team-b")
		live.Annotations[oam.AnnotationApplicationIdentitySignature] = "0123456789abcdef.AAAA"
		delete(live.Annotations, oam.AnnotationApplicationGroup)
		copied := stored("alice", "kubevela:team-a")
		copied.Annotations[oam.AnnotationApplicationServiceAccountName] = "deployer"
		copied.Annotations["note"] = "kept"

		CarryIdentity(live, copied)
		Expect(copied.Annotations).To(Equal(map[string]string{
			oam.AnnotationApplicationUsername:          "bob",
			oam.AnnotationApplicationIdentitySignature: "0123456789abcdef.AAAA",
			"note": "kept",
		}))
	})

	It("has a group pattern that is refused at start when groups cannot be matched against it", func() {
		Expect(CheckGroupPattern()).To(Succeed())
		AuthenticationGroupPattern = "kubevela:("
		Expect(CheckGroupPattern()).To(MatchError(ContainSubstring("--authentication-group-pattern")))
	})

	It("is read as written with AuthenticateApplication off", func() {
		gate(features.AuthenticateApplication, false)
		got := GetUserInfoInAnnotation(stored("alice", "kubevela:team-a,devs"))
		Expect(got.GetName()).To(Equal("alice"))
		Expect(got.GetGroups()).To(Equal([]string{"kubevela:team-a", "devs"}))
	})
})

func authUserInfo(username string, groups ...string) authv1.UserInfo {
	return authv1.UserInfo{Username: username, Groups: groups}
}
