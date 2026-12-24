package tests

import "fmt"

func handleAddress(port int) string { return fmt.Sprintf("127.0.0.1:%d", port) }

// unsupported lists the conformance tests that the Blood host doesn't pass, and why. A name that ends in "-" is a prefix.
var unsupported = map[string]string{
	"policy-":   "policy packs in Blood aren't supported",
	"provider-": "providers in Blood aren't supported",
}
