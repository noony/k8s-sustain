package capacity

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-helpers/storage/volume"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Storage is the cluster's PersistentVolumeClaims, PersistentVolumes and
// StorageClasses, as a Reader reads them. The zero value ties no pod to a
// node.
type Storage struct {
	Claims  []corev1.PersistentVolumeClaim
	Volumes []corev1.PersistentVolume
	Classes []storagev1.StorageClass
}

// storageDeadline bounds the read of the cluster's storage, its three lists
// together. A variable only for the tests, which cannot wait for it.
var storageDeadline = 10 * time.Second

// readStorage reads the cluster's storage through r, its three lists at once
// so that one that hangs does not keep the others from answering. A list that
// fails is logged and left empty: what it would have asked of a node is then
// not asked, as a rule the node fit does not model is not, and never leaves a
// pod without a candidate (docs/adr/0019).
func readStorage(ctx context.Context, r client.Reader) Storage {
	var claims corev1.PersistentVolumeClaimList
	var volumes corev1.PersistentVolumeList
	var classes storagev1.StorageClassList
	var reads sync.WaitGroup
	for _, list := range []struct {
		into client.ObjectList
		what string
	}{
		{&claims, "persistentvolumeclaims"}, {&volumes, "persistentvolumes"}, {&classes, "storageclasses"},
	} {
		reads.Go(func() {
			if err := r.List(ctx, list.into); err != nil {
				log.FromContext(ctx).Error(err, "listing storage failed; the node fit counts nodes without what it would have asked of them", "resource", list.what)
			}
		})
	}
	reads.Wait()
	return Storage{Claims: claims.Items, Volumes: volumes.Items, Classes: classes.Items}
}

// storage is a Storage indexed for Candidates, holding only what ties a pod
// to some nodes.
type storage struct {
	claims map[types.NamespacedName]claim
	// volumes is what each PersistentVolume with a required node affinity
	// asks of a node, by volume name.
	volumes map[string]pin
	// classes is what each StorageClass with allowedTopologies asks of a
	// node, by class name.
	classes map[string]pin
}

// claim is what a PersistentVolumeClaim is bound to, volume, or the class its
// volume is to be provisioned from while it is not bound.
type claim struct {
	volume, class string
}

func storageOf(s Storage) storage {
	out := storage{claims: map[types.NamespacedName]claim{}, volumes: map[string]pin{}, classes: map[string]pin{}}
	for i := range s.Claims {
		c := &s.Claims[i]
		bound := claim{volume: c.Spec.VolumeName}
		if c.Spec.StorageClassName != nil {
			bound.class = *c.Spec.StorageClassName
		}
		out.claims[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = bound
	}
	for i := range s.Volumes {
		if pv := VolumeAffinityOnly(&s.Volumes[i]); pv.Spec.NodeAffinity != nil {
			out.volumes[pv.Name] = pin{volume: pv, key: asKey("volume", pv.Name, pv.Spec.NodeAffinity.Required)}
		}
	}
	for i := range s.Classes {
		if c := ClassTopologiesOnly(&s.Classes[i]); len(c.AllowedTopologies) > 0 {
			out.classes[c.Name] = pin{topologies: c.AllowedTopologies, key: asKey("class", c.Name, c.AllowedTopologies)}
		}
	}
	return out
}

// asKey is a pin's key: what it asks, so that two volumes or two classes
// asking the same of a node share one; the name of the object when what it
// asks cannot be written.
func asKey(kind, name string, asks any) string {
	written, err := json.Marshal(asks)
	if err != nil {
		return kind + "/" + name
	}
	return kind + ":" + string(written)
}

// pin is what one of a pod's claims asks of a node: the node affinity of the
// volume it is bound to, or, for a claim not bound yet, the topologies its
// class provisions volumes in.
type pin struct {
	volume     *corev1.PersistentVolume
	topologies []corev1.TopologySelectorTerm
	// key tells pins apart: two with the same key admit the same nodes.
	key string
}

// pinning is what the claims p names ask of a node. A claim that is gone, one
// bound to a volume that is gone or has no node affinity, and an unbound one
// whose class is gone or allows every topology ask nothing.
func (s storage) pinning(p Placement) []pin {
	var out []pin
	for _, name := range p.Claims {
		c, ok := s.claims[types.NamespacedName{Namespace: p.Namespace, Name: name}]
		switch {
		case !ok:
		case c.volume != "":
			if asks, ok := s.volumes[c.volume]; ok {
				out = append(out, asks)
			}
		default:
			if asks, ok := s.classes[c.class]; ok {
				out = append(out, asks)
			}
		}
	}
	return out
}

// admits reports whether a volume asking p can be used from a node carrying
// labels: they satisfy the volume's node affinity, as the scheduler matches
// it, or one of the class's topologies.
func (p pin) admits(labels map[string]string) bool {
	if p.volume != nil {
		return volume.CheckNodeAffinity(p.volume, labels) == nil
	}
	return topologiesAdmit(p.topologies, labels)
}

// topologiesAdmit reports whether labels satisfy one of terms, as the
// scheduler matches a StorageClass's allowedTopologies: a term asks, for each
// of its keys, that the label hold one of the values, and a term asking
// nothing matches no node. The helper the scheduler uses for it is in
// k8s.io/kubernetes, which is not published to be imported.
func topologiesAdmit(terms []corev1.TopologySelectorTerm, labels map[string]string) bool {
	for _, term := range terms {
		if len(term.MatchLabelExpressions) == 0 {
			continue
		}
		matches := true
		for _, expr := range term.MatchLabelExpressions {
			value, ok := labels[expr.Key]
			if !ok || !slices.Contains(expr.Values, value) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

// ClaimBindingOnly is c reduced to what the candidates read of a
// PersistentVolumeClaim, the volume it is bound to and its class, under the
// namespace, name, UID and resourceVersion that identify the object, for an
// informer that holds claims only for that. c is left as it is.
func ClaimBindingOnly(c *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	out := &corev1.PersistentVolumeClaim{TypeMeta: c.TypeMeta, ObjectMeta: identityOf(&c.ObjectMeta)}
	out.Spec.VolumeName = c.Spec.VolumeName
	if c.Spec.StorageClassName != nil {
		class := *c.Spec.StorageClassName
		out.Spec.StorageClassName = &class
	}
	return out
}

// VolumeAffinityOnly is pv reduced to what the candidates read of a
// PersistentVolume, its required node affinity, as ClaimBindingOnly reduces a
// claim. Its node affinity is nil when it requires none.
func VolumeAffinityOnly(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	out := &corev1.PersistentVolume{TypeMeta: pv.TypeMeta, ObjectMeta: identityOf(&pv.ObjectMeta)}
	if a := pv.Spec.NodeAffinity; a != nil && a.Required != nil {
		out.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: a.Required.DeepCopy()}
	}
	return out
}

// ClassTopologiesOnly is c reduced to what the candidates read of a
// StorageClass, its allowedTopologies, as ClaimBindingOnly reduces a claim.
func ClassTopologiesOnly(c *storagev1.StorageClass) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		TypeMeta:          c.TypeMeta,
		ObjectMeta:        identityOf(&c.ObjectMeta),
		AllowedTopologies: c.DeepCopy().AllowedTopologies,
	}
}

func identityOf(m *metav1.ObjectMeta) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: m.Namespace, Name: m.Name, UID: m.UID, ResourceVersion: m.ResourceVersion}
}
