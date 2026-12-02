package config

import (
	"os"
	"testing"
)

// The example and the repository's own config must stay valid.
func TestShippedConfigsParse(t *testing.T) {
	for _, path := range []string{"../../examples/.reviewbot.yaml", "../../.reviewbot.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(data); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}
