package Lookup

import "testing"

func TestCreateMuxForLookupDoesNotExposePProf(t *testing.T) {
	mappings := (&NodeLookupClient{}).CreateMuxForLookup()
	for _, mapping := range mappings {
		if mapping.Path == "/pprof" || mapping.Path == "/debug/pprof/" {
			t.Fatalf("pprof route must not be exposed on the service API: %s", mapping.Path)
		}
	}
}
