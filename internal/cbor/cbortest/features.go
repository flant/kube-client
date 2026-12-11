package cbortest

import (
	"testing"

	"k8s.io/client-go/features"
	featuretesting "k8s.io/client-go/features/testing"
)

// ForEachCBORFeatureCombination runs fn under each supported client-go gate
// configuration. The subtests run serially because the gates are global.
func ForEachCBORFeatureCombination(t *testing.T, fn func(*testing.T)) {
	t.Helper()

	for _, gates := range []struct {
		name   string
		allow  bool
		prefer bool
	}{
		{name: "both disabled"},
		{name: "allow enabled", allow: true},
		{name: "both enabled", allow: true, prefer: true},
	} {
		t.Run(gates.name, func(t *testing.T) {
			featuretesting.SetFeatureDuringTest(t, features.ClientsAllowCBOR, gates.allow)
			featuretesting.SetFeatureDuringTest(t, features.ClientsPreferCBOR, gates.prefer)
			fn(t)
		})
	}
}
