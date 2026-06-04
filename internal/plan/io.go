// SPDX-License-Identifier: Apache-2.0
package plan

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Save writes the plan as YAML to path.
func Save(p Plan, path string) error {
	b, err := yaml.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal plan: %w", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return fmt.Errorf("write plan %s: %w", path, err)
	}
	return nil
}

// Load reads a plan from a YAML file.
func Load(path string) (Plan, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- path is user-supplied input by design
	if err != nil {
		return Plan{}, fmt.Errorf("read plan %s: %w", path, err)
	}
	var p Plan
	if err := yaml.Unmarshal(b, &p); err != nil {
		return Plan{}, fmt.Errorf("unmarshal plan %s: %w", path, err)
	}
	return p, nil
}

// Marshal returns the YAML encoding of the plan.
func Marshal(p Plan) ([]byte, error) {
	return yaml.Marshal(p)
}
