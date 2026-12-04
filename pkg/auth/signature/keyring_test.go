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

package signature

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/oam-dev/kubevela/apis/core.oam.dev/v1beta1"
	"github.com/oam-dev/kubevela/pkg/oam"
)

const systemNamespace = "vela-system"

func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(v1beta1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

// stamped is the metadata of an Application the webhook stamped for alice.
func stamped() *metav1.ObjectMeta {
	return &metav1.ObjectMeta{Name: "example", Namespace: "team-a", Annotations: map[string]string{
		oam.AnnotationApplicationUsername: "alice",
		oam.AnnotationApplicationGroup:    "kubevela:team-a",
	}}
}

var _ = Describe("The signature on an Application's identity", func() {
	var (
		ctx context.Context
		cli client.Client
	)

	// started is a vela-core process: a Keyring with a new key pair, its public key published.
	started := func() *Keyring {
		keyring, err := New(cli, systemNamespace, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(keyring.Publish(ctx)).To(Succeed())
		return keyring
	}

	BeforeEach(func() {
		ctx = context.Background()
		cli = fake.NewClientBuilder().WithScheme(newScheme()).Build()
	})

	It("is accepted for the identity it was made for", func() {
		keyring := started()
		meta := stamped()
		keyring.Sign(meta)
		Expect(meta.Annotations).To(HaveKey(oam.AnnotationApplicationIdentitySignature))
		Expect(keyring.Verify(ctx, meta)).To(BeTrue())
	})

	It("keeps the private key out of the cluster", func() {
		keyring := started()
		keys := &corev1.ConfigMap{}
		Expect(cli.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: KeysConfigMapName}, keys)).To(Succeed())
		Expect(keys.Data).To(HaveLen(1))
		for _, value := range keys.Data {
			Expect(value).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString(keyring.private)))
			Expect(value).NotTo(ContainSubstring(base64.StdEncoding.EncodeToString(keyring.private.Seed())))
		}
	})

	DescribeTable("is refused once the identity or the Application it names is changed",
		func(change func(meta *metav1.ObjectMeta)) {
			keyring := started()
			meta := stamped()
			keyring.Sign(meta)
			change(meta)
			Expect(keyring.Verify(ctx, meta)).To(BeFalse())
		},
		Entry("another username", func(meta *metav1.ObjectMeta) {
			meta.Annotations[oam.AnnotationApplicationUsername] = "bob"
		}),
		Entry("another group", func(meta *metav1.ObjectMeta) {
			meta.Annotations[oam.AnnotationApplicationGroup] = "kubevela:admins"
		}),
		Entry("a group added", func(meta *metav1.ObjectMeta) {
			meta.Annotations[oam.AnnotationApplicationGroup] = "kubevela:team-a,system:masters"
		}),
		Entry("a service account named", func(meta *metav1.ObjectMeta) {
			delete(meta.Annotations, oam.AnnotationApplicationUsername)
			meta.Annotations[oam.AnnotationApplicationServiceAccountName] = "deployer"
		}),
		Entry("the username removed", func(meta *metav1.ObjectMeta) {
			delete(meta.Annotations, oam.AnnotationApplicationUsername)
		}),
		Entry("copied to an Application of another name", func(meta *metav1.ObjectMeta) { meta.Name = "other" }),
		Entry("copied to another namespace", func(meta *metav1.ObjectMeta) { meta.Namespace = "team-b" }),
		Entry("the signature removed", func(meta *metav1.ObjectMeta) {
			delete(meta.Annotations, oam.AnnotationApplicationIdentitySignature)
		}),
		Entry("a signature that is not one", func(meta *metav1.ObjectMeta) {
			meta.Annotations[oam.AnnotationApplicationIdentitySignature] = "not-a-signature"
		}),
	)

	It("is refused when no identity was signed at all", func() {
		Expect(started().Verify(ctx, stamped())).To(BeFalse())
	})

	It("is refused when made with a key vela-core never published", func() {
		keyring := started()
		_, private, err := ed25519.GenerateKey(nil)
		Expect(err).NotTo(HaveOccurred())
		outsider := &Keyring{keyID: "0123456789abcdef", private: private}
		meta := stamped()
		outsider.Sign(meta)
		Expect(keyring.Verify(ctx, meta)).To(BeFalse())
	})

	It("is still accepted after vela-core restarts with a new key", func() {
		meta := stamped()
		started().Sign(meta)

		restarted := started()
		Expect(restarted.Verify(ctx, meta)).To(BeTrue(), "the old public key is still published")
		fresh := stamped()
		restarted.Sign(fresh)
		Expect(fresh.Annotations[oam.AnnotationApplicationIdentitySignature]).
			NotTo(Equal(meta.Annotations[oam.AnnotationApplicationIdentitySignature]), "a new key signs after the restart")
	})

	It("is accepted by a replica that learns of the signer's key later", func() {
		verifier := started()
		signer := started() // publishes after verifier loaded the keys
		meta := stamped()
		signer.Sign(meta)
		Expect(verifier.Verify(ctx, meta)).To(BeTrue())
	})

	It("is verified but not made by a process that does not sign", func() {
		signer := started()
		meta := stamped()
		signer.Sign(meta)

		worker, err := New(cli, systemNamespace, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(worker.Publish(ctx)).To(Succeed())
		Expect(worker.Verify(ctx, meta)).To(BeTrue())

		unsigned := stamped()
		worker.Sign(unsigned)
		Expect(unsigned.Annotations).NotTo(HaveKey(oam.AnnotationApplicationIdentitySignature))
		keys := &corev1.ConfigMap{}
		Expect(cli.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: KeysConfigMapName}, keys)).To(Succeed())
		Expect(keys.Data).To(HaveLen(1), "a process that does not sign publishes no key")
	})

	It("is accepted for an Application created from a generateName", func() {
		keyring := started()
		atAdmission := stamped()
		atAdmission.Name, atAdmission.GenerateName = "", "example-"
		keyring.Sign(atAdmission)

		stored := atAdmission.DeepCopy()
		stored.Name = "example-x7k2p"
		Expect(keyring.Verify(ctx, stored)).To(BeTrue())

		elsewhere := stored.DeepCopy()
		elsewhere.GenerateName = "other-"
		Expect(keyring.Verify(ctx, elsewhere)).To(BeFalse())
	})

	It("is looked for again after the keys could not be read", func() {
		signer := started()
		meta := stamped()
		signer.Sign(meta)

		failing := true
		flaky := fake.NewClientBuilder().WithScheme(newScheme()).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if failing {
					return errors.New("the API server is away")
				}
				return cli.Get(ctx, key, obj, opts...)
			},
		}).Build()
		verifier, err := New(flaky, systemNamespace, false)
		Expect(err).NotTo(HaveOccurred())

		Expect(verifier.Verify(ctx, meta)).To(BeFalse())
		failing = false
		Expect(verifier.Verify(ctx, meta)).To(BeTrue(), "the failed read is not remembered as an unknown key")
	})

	Describe("after a restart", func() {
		application := func(name string, meta *metav1.ObjectMeta) *v1beta1.Application {
			app := &v1beta1.Application{ObjectMeta: *meta.DeepCopy()}
			app.Name = name
			return app
		}
		signatureOf := func(name string) string {
			app := &v1beta1.Application{}
			Expect(cli.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: name}, app)).To(Succeed())
			return app.Annotations[oam.AnnotationApplicationIdentitySignature]
		}
		publishedKeys := func() map[string]string {
			keys := &corev1.ConfigMap{}
			Expect(cli.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: KeysConfigMapName}, keys)).To(Succeed())
			return keys.Data
		}
		// later is a process started after the keys published so far went without renewal for d.
		later := func(d time.Duration) *Keyring {
			at := time.Now().Add(d)
			keyring, err := New(cli, systemNamespace, true)
			Expect(err).NotTo(HaveOccurred())
			keyring.now = func() time.Time { return at }
			Expect(keyring.Publish(ctx)).To(Succeed())
			return keyring
		}

		It("signs again, with the new key, what a key without a process signed, and nothing else", func() {
			old := started()
			signed := stamped()
			signed.Name = "signed"
			old.Sign(signed)
			forged := stamped()
			forged.Name = "forged"
			forged.Annotations[oam.AnnotationApplicationIdentitySignature] = old.keyID + ".AAAA"
			Expect(cli.Create(ctx, application("signed", signed))).To(Succeed())
			Expect(cli.Create(ctx, application("unsigned", stamped()))).To(Succeed())
			Expect(cli.Create(ctx, application("forged", forged))).To(Succeed())

			restarted := later(2 * HolderTimeout)
			Expect(restarted.Resign(ctx)).To(Succeed())

			resigned := &v1beta1.Application{}
			Expect(cli.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: "signed"}, resigned)).To(Succeed())
			Expect(resigned.Annotations[oam.AnnotationApplicationIdentitySignature]).To(HavePrefix(restarted.keyID + "."))
			Expect(restarted.Verify(ctx, &resigned.ObjectMeta)).To(BeTrue())
			Expect(signatureOf("unsigned")).To(BeEmpty(), "an identity nobody signed is not vouched for")
			Expect(signatureOf("forged")).To(Equal(old.keyID+".AAAA"), "nor is one with a signature that does not verify")
		})

		It("leaves to a replica that still holds its key what that replica signed", func() {
			replica := started()
			meta := stamped()
			replica.Sign(meta)
			Expect(cli.Create(ctx, application("example", meta))).To(Succeed())

			leader := started()
			Expect(leader.Resign(ctx)).To(Succeed())
			Expect(signatureOf("example")).To(HavePrefix(replica.keyID + "."))
		})

		It("forgets a key no process holds once nothing is signed with it", func() {
			old := started()
			meta := stamped()
			old.Sign(meta)
			Expect(cli.Create(ctx, application("example", meta))).To(Succeed())

			restarted := later(2 * KeyRetention)
			Expect(publishedKeys()).To(HaveKey(old.keyID))

			Expect(restarted.Resign(ctx)).To(Succeed())
			Expect(signatureOf("example")).To(HavePrefix(restarted.keyID + "."))
			Expect(publishedKeys()).To(HaveKey(restarted.keyID))
			Expect(publishedKeys()).NotTo(HaveKey(old.keyID))
		})

		It("keeps a key renewed a moment ago, and one an Application still names", func() {
			idle := started()
			gone := started()
			meta := stamped()
			gone.Sign(meta)
			meta.Annotations[oam.AnnotationApplicationGroup] = "kubevela:admins" // no longer verifies, so is not signed again
			Expect(cli.Create(ctx, application("example", meta))).To(Succeed())

			leader := started()
			Expect(leader.Resign(ctx)).To(Succeed())
			Expect(publishedKeys()).To(HaveKey(idle.keyID), "renewed a moment ago")

			leader = later(2 * KeyRetention)
			Expect(leader.Resign(ctx)).To(Succeed())
			Expect(publishedKeys()).NotTo(HaveKey(idle.keyID), "not renewed for longer than the retention")
			Expect(publishedKeys()).To(HaveKey(gone.keyID), "an Application still names it")
		})
	})
})
