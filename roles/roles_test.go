package roles

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

func TestEmbeddedRoleFiles(t *testing.T) {
	for _, path := range []string{"worker.md", "dispatcher.md", "architect.md", "previous/worker.md", "previous/dispatcher.md"} {
		t.Run(path, func(t *testing.T) {
			data, err := Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) == 0 {
				t.Fatal("empty role file")
			}
		})
	}
}

func TestPreviousRoleFilesMatchShippedDigests(t *testing.T) {
	for path, want := range map[string]string{
		"previous/worker.md":     "fe94246b94258e7d574e9e527ce5d8e648d1181d6885b1b7f08953538cca6ba9",
		"previous/dispatcher.md": "ebf8446a9efd96e6505bfd273ffe9865658d32b6611324b3bca97e859bd50a55",
	} {
		t.Run(path, func(t *testing.T) {
			data, err := Files.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != want {
				t.Fatalf("digest=%s want %s", got, want)
			}
		})
	}
}
