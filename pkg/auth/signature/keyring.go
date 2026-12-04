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

// Package signature lets the controller tell an identity the Application mutating webhook
// stamped from one written by hand. The webhook signs the username and group it stamps with a
// private key that exists only in the memory of the vela-core process. The public half is
// published in a ConfigMap, so the signature still verifies after that process is gone, and
// nothing that can make a signature is ever stored.
package signature

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/oam-dev/kubevela/apis/core.oam.dev/v1beta1"
	"github.com/oam-dev/kubevela/pkg/oam"
)

const (
	// KeysConfigMapName is the ConfigMap, in the namespace vela-core runs in, that holds the
	// public keys identity signatures are verified with.
	KeysConfigMapName = "vela-core-identity-keys"

	// RenewInterval is how often a process that signs renews its public key in the ConfigMap,
	// and how often the leader signs again what older keys signed.
	RenewInterval = 5 * time.Minute

	// HolderTimeout is how long after its last renewal a key is taken to have lost the process
	// that held it. What such a key signed is then signed again by the leader.
	HolderTimeout = 3 * RenewInterval

	// KeyRetention is how long a public key stays published after its process last renewed it,
	// when no Application is signed with it any more.
	KeyRetention = time.Hour

	// resignPageSize is how many Applications one request lists when signing again.
	resignPageSize = 500

	// payloadVersion changes when what is signed changes, so an older signature never verifies
	// against a newer payload by accident.
	payloadVersion = "kubevela-identity-v1"

	// unknownKeyRetry is how long a key that is not published is taken to stay that way before
	// the ConfigMap is read again for it.
	unknownKeyRetry = 30 * time.Second
	// unknownKeyLimit bounds how many unpublished key names are remembered.
	unknownKeyLimit = 1024
)

// publishedKey is one entry of the ConfigMap, under the key's name.
type publishedKey struct {
	PublicKey []byte    `json:"publicKey"`
	RenewTime time.Time `json:"renewTime"`
}

// Keyring signs identities with the key of this process and verifies them against every key
// published.
type Keyring struct {
	client    client.Client
	namespace string
	now       func() time.Time

	// keyID and private are empty in a process that only verifies.
	keyID   string
	private ed25519.PrivateKey

	mu      sync.RWMutex
	public  map[string]ed25519.PublicKey
	renewed map[string]time.Time
	unknown map[string]time.Time
}

// New returns a Keyring that reads and publishes keys in namespace through c, which must not
// depend on a cache that is not started. With signing it holds a new key pair; without, it only
// verifies. Publish must succeed before it is used.
func New(c client.Client, namespace string, signing bool) (*Keyring, error) {
	keyring := &Keyring{client: c, namespace: namespace, now: time.Now,
		public: map[string]ed25519.PublicKey{}, renewed: map[string]time.Time{}, unknown: map[string]time.Time{}}
	if signing {
		public, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			return nil, errors.Wrap(err, "failed to generate the identity signing key")
		}
		sum := sha256.Sum256(public)
		keyring.keyID, keyring.private = hex.EncodeToString(sum[:8]), private
	}
	return keyring, nil
}

// Publish writes this process's public key to the ConfigMap, creating it when absent, with the
// time as its renewal, and loads every key published. A process that only verifies writes
// nothing.
func (k *Keyring) Publish(ctx context.Context) error {
	if k.private == nil {
		return k.reload(ctx)
	}
	return k.updateKeys(ctx, func(keys map[string]string) error {
		entry, err := json.Marshal(publishedKey{PublicKey: k.private.Public().(ed25519.PublicKey), RenewTime: k.now().UTC()})
		if err != nil {
			return err
		}
		keys[k.keyID] = string(entry)
		return nil
	})
}

// updateKeys applies change to the ConfigMap's data, creating the ConfigMap when absent and
// starting over when another process wrote it meanwhile, then loads the keys it holds. A change
// that leaves the data as it was writes nothing.
func (k *Keyring) updateKeys(ctx context.Context, change func(keys map[string]string) error) error {
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		keys := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: k.namespace, Name: KeysConfigMapName}}
		err := k.client.Get(ctx, client.ObjectKeyFromObject(keys), keys)
		absent := apierrors.IsNotFound(err)
		if err != nil && !absent {
			return err
		}
		if keys.Data == nil {
			keys.Data = map[string]string{}
		}
		before := maps.Clone(keys.Data)
		if err := change(keys.Data); err != nil {
			return err
		}
		switch {
		case absent:
			err = k.client.Create(ctx, keys)
		case !maps.Equal(before, keys.Data):
			err = k.client.Update(ctx, keys)
		}
		if err != nil {
			return err
		}
		k.load(keys)
		return nil
	})
}

// reload loads the keys published. A ConfigMap that does not exist yet holds none.
func (k *Keyring) reload(ctx context.Context) error {
	keys := &corev1.ConfigMap{}
	if err := k.client.Get(ctx, client.ObjectKey{Namespace: k.namespace, Name: KeysConfigMapName}, keys); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		keys = &corev1.ConfigMap{}
	}
	k.load(keys)
	return nil
}

func (k *Keyring) load(keys *corev1.ConfigMap) {
	public := make(map[string]ed25519.PublicKey, len(keys.Data))
	renewed := make(map[string]time.Time, len(keys.Data))
	for id, value := range keys.Data {
		if entry, ok := parsePublishedKey(value); ok {
			public[id], renewed[id] = entry.PublicKey, entry.RenewTime
		}
	}
	if k.private != nil {
		// This process's own key is never forgotten: what it signed must verify here even
		// while the ConfigMap is without the key, until the next renewal publishes it again.
		if _, published := public[k.keyID]; !published {
			klog.InfoS("This process's identity signing key is not published; it is published again at the next renewal",
				"configMap", klog.KRef(k.namespace, KeysConfigMapName), "key", k.keyID)
			public[k.keyID] = k.private.Public().(ed25519.PublicKey)
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.public, k.renewed = public, renewed
	for id := range k.unknown {
		if _, ok := public[id]; ok {
			delete(k.unknown, id)
		}
	}
}

func parsePublishedKey(value string) (publishedKey, bool) {
	entry := publishedKey{}
	if err := json.Unmarshal([]byte(value), &entry); err != nil || len(entry.PublicKey) != ed25519.PublicKeySize {
		return publishedKey{}, false
	}
	return entry, true
}

// payload is what a signature covers: the Application the identity is for, and every
// annotation the identity is read from, the service account included, so that none can be
// added to a signed identity afterwards. It is JSON so that no value can be mistaken for the
// start of the next.
//
// The Application is named by its name. Only one created from a generateName has none yet
// when the webhook signs it at admission; that signature names it by the generateName instead
// (provisional), until the leader signs it again by its name.
func payload(meta *metav1.ObjectMeta, provisional bool) []byte {
	annotations := meta.GetAnnotations()
	namedBy, name := "name", meta.GetName()
	if provisional {
		namedBy, name = "generateName", meta.GetGenerateName()
	}
	bs, _ := json.Marshal([]string{payloadVersion, meta.GetNamespace(), namedBy, name,
		annotations[oam.AnnotationApplicationUsername], annotations[oam.AnnotationApplicationGroup],
		annotations[oam.AnnotationApplicationServiceAccountName]})
	return bs
}

// Sign records, on meta, this process's signature over the identity meta carries. A process
// that only verifies records nothing.
func (k *Keyring) Sign(meta *metav1.ObjectMeta) {
	if k.private == nil {
		return
	}
	signature := ed25519.Sign(k.private, payload(meta, meta.GetName() == ""))
	metav1.SetMetaDataAnnotation(meta, oam.AnnotationApplicationIdentitySignature,
		k.keyID+"."+base64.RawURLEncoding.EncodeToString(signature))
}

// signedWith divides the signature annotation into the name of the key and the signature.
func signedWith(meta *metav1.ObjectMeta) (keyID string, signature []byte, ok bool) {
	keyID, encoded, found := strings.Cut(meta.GetAnnotations()[oam.AnnotationApplicationIdentitySignature], ".")
	if !found || keyID == "" {
		return "", nil, false
	}
	signature, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", nil, false
	}
	return keyID, signature, true
}

// Verify reports whether the identity meta carries was signed, for this Application, with a
// published key. A key that is not known is looked for in the ConfigMap once before the
// signature is refused, since another replica may have published it after the last load.
func (k *Keyring) Verify(ctx context.Context, meta *metav1.ObjectMeta) bool {
	verified, _ := k.verify(ctx, meta)
	return verified
}

// verify is Verify, and also reports whether the signature names the Application by its
// generateName only, as one made at the admission of a create from a generateName does.
func (k *Keyring) verify(ctx context.Context, meta *metav1.ObjectMeta) (verified, provisional bool) {
	keyID, signature, ok := signedWith(meta)
	if !ok {
		return false, false
	}
	public, ok := k.publicKey(keyID)
	if !ok && k.worthLookingFor(keyID) {
		if err := k.reload(ctx); err != nil {
			// Not remembered as unknown: the key may well be published, and the next
			// reconcile should look again rather than refuse the identity for a while.
			klog.ErrorS(err, "Failed to read the identity signing keys", "configMap", klog.KRef(k.namespace, KeysConfigMapName))
			return false, false
		}
		if public, ok = k.publicKey(keyID); !ok {
			k.rememberUnknown(keyID)
		}
	}
	switch {
	case !ok:
		return false, false
	case ed25519.Verify(public, payload(meta, false), signature):
		return true, false
	case meta.GetGenerateName() != "" && ed25519.Verify(public, payload(meta, true), signature):
		return true, true
	}
	return false, false
}

func (k *Keyring) publicKey(keyID string) (ed25519.PublicKey, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	public, ok := k.public[keyID]
	return public, ok
}

// worthLookingFor reports whether the ConfigMap is worth reading for a key that is not known:
// not when it was read for that key a moment ago. A name anyone can write must not make every
// reconcile read the ConfigMap again.
func (k *Keyring) worthLookingFor(keyID string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	last, ok := k.unknown[keyID]
	return !ok || k.now().Sub(last) >= unknownKeyRetry
}

func (k *Keyring) rememberUnknown(keyID string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.unknown) >= unknownKeyLimit {
		k.unknown = map[string]time.Time{}
	}
	k.unknown[keyID] = k.now()
}

// Resign signs again, with this process's key, every Application whose identity was signed by
// a key that has lost its process, or provisionally at its creation, then removes from the ConfigMap each key that no Application
// names and that no process has renewed within KeyRetention. An identity without a signature
// that verifies is left as it is: signing it would vouch for something the webhook never
// stamped. A key another replica still holds is left to sign for itself.
//
// Applications are read through the Keyring's own client and not a cache: with sharding a
// process caches only the Applications of its shard, and a key is needed for as long as any
// Application of any shard names it.
func (k *Keyring) Resign(ctx context.Context) error {
	if k.private == nil {
		return nil
	}
	named := map[string]bool{}
	apps := &metav1.PartialObjectMetadataList{}
	apps.SetGroupVersionKind(v1beta1.ApplicationKindVersionKind)
	for {
		if err := k.client.List(ctx, apps, client.Limit(resignPageSize), client.Continue(apps.GetContinue())); err != nil {
			return errors.Wrap(err, "failed to list Applications to sign again")
		}
		for i := range apps.Items {
			named[k.resign(ctx, &apps.Items[i])] = true
		}
		if apps.GetContinue() == "" {
			break
		}
	}
	return k.updateKeys(ctx, func(keys map[string]string) error {
		for id, value := range keys {
			entry, ok := parsePublishedKey(value)
			if id == k.keyID || named[id] || (ok && k.now().Sub(entry.RenewTime) <= KeyRetention) {
				continue
			}
			delete(keys, id)
		}
		return nil
	})
}

// resign signs app's identity with this process's key when a key without a process signed it,
// or when the signature is a provisional one, and returns the name of the key app's signature
// names afterwards, or "" for none.
func (k *Keyring) resign(ctx context.Context, app *metav1.PartialObjectMetadata) string {
	keyID, _, ok := signedWith(&app.ObjectMeta)
	if !ok {
		return ""
	}
	verified, provisional := k.verify(ctx, &app.ObjectMeta)
	if !verified || (!provisional && (keyID == k.keyID || !k.holderGone(keyID))) {
		return keyID
	}
	// An item of a metadata list does not say what it is the metadata of, and the patch
	// needs that to find the resource.
	app.SetGroupVersionKind(v1beta1.ApplicationKindVersionKind)
	// The lock on the resource version leaves alone an Application written since it was
	// listed: its identity may have changed, and the next pass sees it again.
	patch := client.MergeFromWithOptions(app.DeepCopy(), client.MergeFromWithOptimisticLock{})
	k.Sign(&app.ObjectMeta)
	signed := app.Annotations[oam.AnnotationApplicationIdentitySignature]
	if err := k.client.Patch(ctx, app, patch); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			klog.V(2).InfoS("An Application changed while its identity was being signed again; the next pass sees it",
				"application", klog.KObj(app), "reason", err.Error())
		} else {
			klog.ErrorS(err, "Failed to sign the identity of an Application again", "application", klog.KObj(app))
		}
		return keyID
	}
	// The webhook lets this process's writes through as they are. Were it not to know them for
	// vela-core's, it would put the old signature back, and the old key is then still needed.
	if app.Annotations[oam.AnnotationApplicationIdentitySignature] != signed {
		klog.InfoS("The signature this process wrote on an Application was not kept; the webhook does not take this process for vela-core",
			"application", klog.KObj(app))
		return keyID
	}
	klog.InfoS("Signed the identity of an Application again", "application", klog.KObj(app), "from", keyID, "to", k.keyID)
	return k.keyID
}

// holderGone reports whether the key is published and has not been renewed within
// HolderTimeout, so that no process is left to sign with it.
func (k *Keyring) holderGone(keyID string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	renewed, ok := k.renewed[keyID]
	return ok && k.now().Sub(renewed) > HolderTimeout
}

// periodic runs fn when the manager starts it and every RenewInterval after.
type periodic struct {
	leaderOnly bool
	fn         func(ctx context.Context)
}

func (p periodic) Start(ctx context.Context) error {
	wait.UntilWithContext(ctx, p.fn, RenewInterval)
	return nil
}

func (p periodic) NeedLeaderElection() bool { return p.leaderOnly }

// Renewer keeps this process's public key published, in every replica, and picks up the keys
// other replicas publish and drop. A process that only verifies publishes nothing and only
// picks them up.
func (k *Keyring) Renewer() manager.Runnable {
	return periodic{fn: func(ctx context.Context) {
		if err := k.Publish(ctx); err != nil {
			klog.ErrorS(err, "Failed to renew the identity signing key", "configMap", klog.KRef(k.namespace, KeysConfigMapName))
		}
	}}
}

// Resigner signs again, in the leader, what keys without a process signed, and removes the keys
// nothing needs any more.
func (k *Keyring) Resigner() manager.Runnable {
	return periodic{leaderOnly: true, fn: func(ctx context.Context) {
		if err := k.Resign(ctx); err != nil {
			klog.ErrorS(err, "Failed to sign Application identities again")
		}
	}}
}
