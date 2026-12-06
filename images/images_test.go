package images

import (
	"os"
	"strings"
	"testing"
)

// The docs show the example in full; they must show the file as it is.
func TestDocsShowTheExample(t *testing.T) {
	doc, err := os.ReadFile("../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "```dockerfile\n"+ExampleDockerfile+"```") {
		t.Fatal("docs/configuration.md is out of step with images/example/Dockerfile: paste the file into its \"An example to start from\" block")
	}
}
