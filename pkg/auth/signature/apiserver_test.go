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
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/oam-dev/kubevela/apis/core.oam.dev/common"
	"github.com/oam-dev/kubevela/apis/core.oam.dev/v1beta1"
	"github.com/oam-dev/kubevela/pkg/oam"
)

// A fake client gives every item of a metadata list the kind of what was listed; an API server
// does not. These specs sign again through a client of a real one.
var _ = Describe("Signing again through an API server", Ordered, func() {
	var (
		ctx     = context.Background()
		testEnv *envtest.Environment
		cli     client.Client
	)

	BeforeAll(func() {
		testEnv = &envtest.Environment{
			ControlPlaneStartTimeout: time.Minute,
			ControlPlaneStopTimeout:  time.Minute,
			CRDDirectoryPaths:        []string{filepath.Join("..", "..", "..", "charts", "vela-core", "crds")},
		}
		cfg, err := testEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		cli, err = client.New(cfg, client.Options{Scheme: newScheme()})
		Expect(err).NotTo(HaveOccurred())
		for _, namespace := range []string{systemNamespace, "team-a"} {
			Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		}
	})

	AfterAll(func() {
		Expect(testEnv.Stop()).To(Succeed())
	})

	It("signs with the new key what a key without a process signed, and forgets that key", func() {
		old, err := New(cli, systemNamespace, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(old.Publish(ctx)).To(Succeed())

		names := []string{"one", "two", "three"}
		for _, name := range names {
			meta := stamped()
			meta.Name = name
			old.Sign(meta)
			Expect(cli.Create(ctx, &v1beta1.Application{ObjectMeta: *meta,
				Spec: v1beta1.ApplicationSpec{Components: []common.ApplicationComponent{}}})).To(Succeed())
		}

		at := time.Now().Add(2 * KeyRetention)
		restarted, err := New(cli, systemNamespace, true)
		Expect(err).NotTo(HaveOccurred())
		restarted.now = func() time.Time { return at }
		Expect(restarted.Publish(ctx)).To(Succeed())
		Expect(restarted.Resign(ctx)).To(Succeed())

		for _, name := range names {
			app := &v1beta1.Application{}
			Expect(cli.Get(ctx, client.ObjectKey{Namespace: "team-a", Name: name}, app)).To(Succeed())
			Expect(app.Annotations[oam.AnnotationApplicationIdentitySignature]).To(HavePrefix(restarted.keyID+"."), name)
			Expect(restarted.Verify(ctx, &app.ObjectMeta)).To(BeTrue(), name)
		}
		keys := &corev1.ConfigMap{}
		Expect(cli.Get(ctx, client.ObjectKey{Namespace: systemNamespace, Name: KeysConfigMapName}, keys)).To(Succeed())
		Expect(keys.Data).To(HaveKey(restarted.keyID))
		Expect(keys.Data).NotTo(HaveKey(old.keyID))
	})
})
