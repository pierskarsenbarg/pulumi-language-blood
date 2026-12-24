package tests

import "fmt"

func handleAddress(port int) string { return fmt.Sprintf("127.0.0.1:%d", port) }

// unsupported lists the conformance tests that the Blood host doesn't pass, and why. A name that ends in "-" is a prefix.
var unsupported = map[string]string{
	"policy-":                            "policy packs in Blood aren't supported",
	"provider-":                          "providers in Blood aren't supported",
	"l2-large-string":                    "Blood's grpc package can't send a message over 4,259,840 bytes",
	"l2-parallel-resources":              "programs register resources in order, unless they use `fork`",
	"l2-raw-string-bytes":                "Blood's `str` is always UTF-8",
	"l2-resource-failure-source-context": "the SDK doesn't know the source position of a registration",
	"l3-deferred-outputs":                "an output has its value as soon as you hold it, so components can't refer to each other in a cycle",
}
