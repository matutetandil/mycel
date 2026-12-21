package ide

import (
	"path/filepath"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/parser"
)

// A configuration asking for a newer Mycel is underlined on the attribute
// that asks, in the file that holds it (#187).
func TestARequiredVersionTheBinaryDoesNotMeetIsFlaggedInTheEditor(t *testing.T) {
	previous := parser.RunningVersion
	parser.RunningVersion = "3.17.0"
	t.Cleanup(func() { parser.RunningVersion = previous })

	e, dir := project(t, map[string]string{
		"connectors.mycel": projectConnectors,
		"service.mycel": `
service {
  name             = "orders"
  required_version = ">= 3.18"
}
`})
	service := filepath.Join(dir, "service.mycel")

	d := withMessage(e.Diagnose(service), "requires mycel >= 3.18")
	if d == nil {
		t.Fatalf("nothing drawn: %v", messages(e.Diagnose(service)))
	}
	if d.File != service || d.Range.Start.Line != 4 {
		t.Errorf("the finding is not on the attribute: file=%s line=%d", d.File, d.Range.Start.Line)
	}
	if got := withMessage(e.Diagnose(filepath.Join(dir, "connectors.mycel")), "requires mycel"); got != nil {
		t.Error("the finding was also reported on the connectors file")
	}
}
