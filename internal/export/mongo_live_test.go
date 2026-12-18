package export

import (
	"os"
	"testing"
)

// TestMongoLive runs against a real server when VITALS_MONGO_TEST_URI is set.
func TestMongoLive(t *testing.T) {
	uri := os.Getenv("VITALS_MONGO_TEST_URI")
	if uri == "" {
		t.Skip("VITALS_MONGO_TEST_URI not set")
	}
	x := New(nil, Config{Type: "mongodb", Destination: uri, Database: "vitals_test", Collection: "metrics", SendLabels: true})
	for i := 0; i < 3; i++ {
		if err := x.send(samples); err != nil {
			t.Fatal(err)
		}
	}
	x.mongo.Close()
	if err := x.send(samples); err != nil { // reconnects
		t.Fatal(err)
	}
}
