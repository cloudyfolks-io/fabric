package netconvert

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// objectsDir is where an export of a region holds the objects. A directory without it
// holds the objects itself.
const objectsDir = "objects"

// Dump is the objects of a region.
type Dump struct {
	objects map[string][]*unstructured.Unstructured // by group/kind
	deleted []*unstructured.Unstructured            // those with a deletionTimestamp
}

// ReadDump reads every YAML and JSON file below dir/objects, or below dir. A file holds
// one object, several documents or a List.
func ReadDump(dir string) (*Dump, error) {
	root := filepath.Join(dir, objectsDir)
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		root = dir
	}
	d := &Dump{objects: map[string][]*unstructured.Unstructured{}}
	objects, err := readObjects(root)
	if err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, fmt.Errorf("%s holds no objects", dir)
	}
	for _, o := range objects {
		if o.GetDeletionTimestamp() != nil {
			d.deleted = append(d.deleted, o)
			continue
		}
		d.add(o)
	}
	return d, nil
}

func (d *Dump) add(o *unstructured.Unstructured) {
	gk := o.GroupVersionKind().GroupKind()
	d.objects[gk.Group+"/"+gk.Kind] = append(d.objects[gk.Group+"/"+gk.Kind], o)
}

// list returns the objects of a kind, by namespace and name.
func (d *Dump) list(group, kind string) []*unstructured.Unstructured {
	out := slices.Clone(d.objects[group+"/"+kind])
	slices.SortFunc(out, func(a, b *unstructured.Unstructured) int {
		return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
	})
	return out
}

func decodeInto(o *unstructured.Unstructured, into any) error {
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, into); err != nil {
		return fmt.Errorf("%s %s: %w", o.GetKind(), o.GetName(), err)
	}
	return nil
}

// decode reads the objects of a kind into T.
func decode[T any](d *Dump, group, kind string) ([]T, error) {
	objects := d.list(group, kind)
	out := make([]T, len(objects))
	for i, o := range objects {
		if err := decodeInto(o, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readObjects(root string) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !slices.Contains([]string{".yaml", ".yml", ".json"}, filepath.Ext(path)) {
			return err
		}
		if entry.Name() == ReportFile {
			return nil
		}
		data, err := os.ReadFile(path) // #nosec G304,G122 -- a directory that the operator names
		if err != nil {
			return err
		}
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			o := &unstructured.Unstructured{}
			if err := decoder.Decode(o); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			switch {
			case len(o.Object) == 0:
			case o.IsList():
				err := o.EachListItem(func(item runtime.Object) error {
					u, ok := item.(*unstructured.Unstructured)
					if !ok {
						return fmt.Errorf("%s: an item of the list is not an object", path)
					}
					out = append(out, u)
					return nil
				})
				if err != nil {
					return err
				}
			default:
				out = append(out, o)
			}
		}
	})
	return out, err
}
