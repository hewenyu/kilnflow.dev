//go:build unix

package runnerkit

import (
	"fmt"
	"os"
)

func runLaunchTest(dir string) int {
	err := Launch(dir, "kiln-runner", []string{"run"}, nil)
	fmt.Fprintln(os.Stderr, "launch:", err)
	return 3
}
