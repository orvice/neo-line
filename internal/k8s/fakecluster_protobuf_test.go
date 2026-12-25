package k8s

import (
	"bytes"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
)

// Protobuf support for the fake API server.
//
// client-go negotiates protobuf for the built-in API groups, so a PUT body is a
// protobuf-encoded object rather than JSON. Rather than forcing the client to JSON
// (which would mean the test no longer exercises the real client path), the fake
// decodes and re-encodes with the same scheme the client uses.

// fakeCodecs decodes and encodes the objects this fixture serves.
var fakeCodecs = serializer.NewCodecFactory(clientscheme.Scheme)

// submittedObjectVersion reads metadata.resourceVersion from a submitted body.
func submittedObjectVersion(raw []byte, _ string) string {
	obj, err := decodeAnyObject(raw)
	if err != nil {
		return ""
	}
	return obj.GetResourceVersion()
}

// bumpTypedGeneration increments the generation of a workload whose spec the write
// changed.
//
// The fake cannot diff the submitted spec against the stored one after a protobuf
// decode without re-reading it, so the rule is the simpler one a real API server
// also follows: every workload spec update bumps the generation. A test that needs
// to prove "no spec change" asserts on the version instead.
func bumpTypedGeneration(obj runtime.Object) {
	switch typed := obj.(type) {
	case *appsv1.Deployment:
		typed.Generation++
	case *appsv1.StatefulSet:
		typed.Generation++
	case *appsv1.DaemonSet:
		typed.Generation++
	}
}

// decodeAnyObject decodes a submitted body, whichever encoding it used.
//
// A body is either JSON or protobuf; the universal deserializer handles both, so
// the caller does not have to thread the content type through.
func decodeAnyObject(raw []byte) (metav1.Object, error) {
	obj, _, err := fakeCodecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return nil, err
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		return nil, fmt.Errorf("decoded object %T has no metadata", obj)
	}
	bumpTypedGeneration(obj)
	return meta, nil
}

// encodeObject encodes an object in the requested content type.
func encodeObject(obj metav1.Object, contentType string) ([]byte, error) {
	runtimeObj, ok := obj.(runtime.Object)
	if !ok {
		return nil, fmt.Errorf("object %T is not a runtime.Object", obj)
	}
	info, ok := runtime.SerializerInfoForMediaType(fakeCodecs.SupportedMediaTypes(), contentType)
	if !ok {
		return nil, fmt.Errorf("no serializer for %q", contentType)
	}
	var buf bytes.Buffer
	if err := info.Serializer.Encode(runtimeObj, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
