package netconvert

import (
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

// Mapping says what the objects do not say. It reads the mapping file of the move of a
// region and ignores what it does not know of it.
type Mapping struct {
	// Projects name the namespace of each project of the operator of the region.
	Projects []ProjectMapping `json:"projects"`
}

// ProjectMapping ties the id in the label bedrock.cloudyfolks.com/project-id to a namespace.
type ProjectMapping struct {
	Namespace  string `json:"namespace"`
	ExternalID string `json:"externalID"`
}

// Overrides are the decisions that a person takes about single objects.
type Overrides struct {
	// Namespaces names the namespace of an object, keyed "<Kind>/<name>" of the old object.
	Namespaces map[string]string `json:"namespaces,omitempty"`
	// Accept lists the objects of blocked findings whose loss is accepted.
	Accept []string `json:"accept,omitempty"`
	// DefaultExternalNetwork becomes the default ExternalNetwork for new ElasticIPs.
	DefaultExternalNetwork string `json:"defaultExternalNetwork,omitempty"`
}

// ReadMapping reads the mapping file and the overrides file. Either may be empty.
func ReadMapping(mappingFile, overridesFile string) (Mapping, Overrides, error) {
	var m Mapping
	var o Overrides
	read := func(name string, into any, strict bool) error {
		if name == "" {
			return nil
		}
		data, err := os.ReadFile(name) // #nosec G304 -- a file that the operator names
		if err != nil {
			return err
		}
		if strict {
			err = yaml.UnmarshalStrict(data, into)
		} else {
			err = yaml.Unmarshal(data, into)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	if err := read(mappingFile, &m, false); err != nil {
		return m, o, err
	}
	return m, o, read(overridesFile, &o, true)
}
