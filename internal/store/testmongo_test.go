package store

import "os"

// testMongoURI returns the MongoDB URI the integration tests should use.
// FISHOPS_TEST_MONGO_URI is the current name; the pre-rename
// NEOLINE_TEST_MONGO_URI is still honoured so an existing CI or developer shell
// keeps running the real-MongoDB matrix instead of silently skipping it.
func testMongoURI() string {
	if uri := os.Getenv("FISHOPS_TEST_MONGO_URI"); uri != "" {
		return uri
	}
	return os.Getenv("NEOLINE_TEST_MONGO_URI")
}
