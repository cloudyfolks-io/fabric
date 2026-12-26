package providernetwork

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Changes says what applying the record would change in its spec, empty for nothing. It is
// what a dry run reports. owned names the fields that an empty value of desired empties.
func Changes(ctx context.Context, reader client.Reader, desired client.Object, owned ...string) (string, error) {
	typ := reflect.TypeOf(desired).Elem()
	current := reflect.New(typ).Interface().(client.Object)
	err := reader.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if k8serrors.IsNotFound(err) {
		return fmt.Sprintf("create the %s %s", typ.Name(), desired.GetName()), nil
	}
	if err != nil {
		return "", err
	}
	var specs [3]map[string]any
	for i, obj := range []client.Object{desired, current, reflect.New(typ).Interface().(client.Object)} {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return "", fmt.Errorf("convert %s %s: %w", typ.Name(), desired.GetName(), err)
		}
		specs[i], _ = content["spec"].(map[string]any)
	}
	wanted, have, empty := specs[0], specs[1], specs[2]
	var fields []string
	for field, value := range wanted {
		if !equality.Semantic.DeepEqual(empty[field], value) && !equality.Semantic.DeepEqual(have[field], value) {
			fields = append(fields, field)
		}
	}
	// Of a field that the caller leaves empty, only an owned one is emptied.
	for _, field := range owned {
		set := have[field] != nil && !equality.Semantic.DeepEqual(have[field], empty[field])
		if set && (wanted[field] == nil || equality.Semantic.DeepEqual(wanted[field], empty[field])) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return "", nil
	}
	slices.Sort(fields)
	return fmt.Sprintf("change %s of the %s %s", strings.Join(fields, ", "), typ.Name(), desired.GetName()), nil
}
