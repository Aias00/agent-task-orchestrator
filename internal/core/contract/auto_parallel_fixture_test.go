package contract

import "testing"

// Reuse the synthetic Git probe from the compatibility suite in the external
// contract test, which also exercises the storage reader.
var FixtureCodecForTest = fixtureCodec

func TestParentParallelSchema(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		schema := submissionSchema(cluster)
		parent := schema["oneOf"].([]object)[1]
		for _, shape := range []object{schema, parent} {
			rule := shape["properties"].(object)["max_parallel"]
			wire, err := Encode(rule)
			if err != nil || string(wire) != `{"oneOf":[{"maximum":16,"minimum":1,"type":"integer"},{"enum":["auto"],"type":"string"}]}` {
				t.Fatalf("cluster=%v max_parallel schema %s: %v", cluster, wire, err)
			}
		}
	}
}
