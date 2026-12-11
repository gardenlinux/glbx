package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/gardenlinux/glbx/internal/version"
)

// ciInterfaceVersion is the version of the machine-readable command surface
// external coordinators (glbx-ci) drive: `graph --format=json [--check-built]`
// (nodes with key/shortName/groupKey/arch, dependency→dependent edges),
// `graph --inputs`, `build --target K --no-recurse --result`,
// `build --check-reproducible --target K --report`, `publish --target`,
// `publish --manifest`, `publish --blob` and `cache blobs list`. Bump it on any
// incompatible change to those flags or their JSON.
const ciInterfaceVersion = 1

// cmdCIInterface prints the CI interface version as JSON so a coordinator can
// refuse an incompatible glbx before scheduling anything.
func cmdCIInterface(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("ci-interface takes no arguments")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{
		"interface": ciInterfaceVersion,
		"glbx":      version.Version,
	})
}
