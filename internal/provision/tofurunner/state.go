package tofurunner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// State is what a workspace's OpenTofu state records about its resources: the only place that knows
// what an existing VM was really created from. Inputs say what was last ASKED for, and the two differ
// exactly when it matters - after an apply that failed, or an image that has moved since.
//
// It is read straight from terraform.tfstate rather than through `tofu show -json`, which needs the
// workspace initialised first, and this is wanted before the inputs of the next apply are written.
type State struct {
	resources []stateResource
}

type stateResource struct {
	Mode      string `json:"mode"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Instances []struct {
		IndexKey   any             `json:"index_key"`
		Attributes json.RawMessage `json:"attributes"`
	} `json:"instances"`
}

// State reads the workspace's state. A workspace that has never been applied has none, which is an
// empty State and not an error.
func (r *Runner) State(ws string) (State, error) {
	b, err := os.ReadFile(filepath.Join(ws, "terraform.tfstate"))
	if os.IsNotExist(err) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("read tofu state: %w", err)
	}
	if len(b) == 0 {
		return State{}, nil // created by a first apply that was killed before it wrote anything
	}
	var f struct {
		Resources []stateResource `json:"resources"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return State{}, fmt.Errorf("parse tofu state: %w", err)
	}
	return State{resources: f.Resources}, nil
}

// Instances returns the raw attributes of every instance of one managed resource, by for_each key - ""
// for a resource that has none.
func (s State) Instances(typ, name string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, res := range s.resources {
		if res.Mode != "managed" || res.Type != typ || res.Name != name {
			continue
		}
		for _, i := range res.Instances {
			key, _ := i.IndexKey.(string)
			out[key] = i.Attributes
		}
	}
	return out
}

// Has reports whether the state holds one instance of a managed resource.
func (s State) Has(typ, name, key string) bool {
	_, ok := s.Instances(typ, name)[key]
	return ok
}

// nodeImages is the golden image each VM was cloned from, from the module's terraform_data.node_image.
func (s State) nodeImages() map[string]string {
	out := map[string]string{}
	for vm, raw := range s.Instances("terraform_data", "node_image") {
		var a struct {
			// terraform_data's input is dynamically typed, which the state stores as a value + type pair.
			Input struct {
				Value string `json:"value"`
			} `json:"input"`
		}
		if json.Unmarshal(raw, &a) == nil {
			out[vm] = a.Input.Value
		}
	}
	return out
}
