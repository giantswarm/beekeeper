// beekeeper is being rebuilt. The previous implementation was removed; this
// placeholder keeps the module, its build and its release pipeline in place
// until the new code lands.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "beekeeper is being rebuilt: this build has no commands yet.")
	os.Exit(1)
}
