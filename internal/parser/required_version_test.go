package parser

import (
	"context"
	"strings"
	"testing"
)

// running sets the binary version the check compares against, for one test.
func running(t *testing.T, version string) {
	t.Helper()
	previous := RunningVersion
	RunningVersion = version
	t.Cleanup(func() { RunningVersion = previous })
}

func TestAConfigurationThatAsksForANewerMycelIsRefused(t *testing.T) {
	running(t, "3.17.0")
	_, err := parseService(t, map[string]string{"config.mycel": `
service {
  name             = "orders"
  required_version = ">= 3.18, < 4"
}
`})
	if err == nil {
		t.Fatal("a configuration asking for >= 3.18 parsed on 3.17.0")
	}
	for _, want := range []string{">= 3.18, < 4", "this is mycel 3.17.0", "config.mycel:4"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q:\n%v", want, err)
		}
	}
}

func TestAConfigurationTheBinarySatisfiesParses(t *testing.T) {
	running(t, "3.18.0")
	cfg, err := parseService(t, map[string]string{"config.mycel": `
service {
  name             = "orders"
  required_version = ">= 3.18, < 4"
}
`})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServiceConfig.RequiredVersion != ">= 3.18, < 4" {
		t.Errorf("RequiredVersion = %q", cfg.ServiceConfig.RequiredVersion)
	}
}

func TestAnUpperBoundRefusesTheNextMajor(t *testing.T) {
	running(t, "4.0.0")
	_, err := parseService(t, map[string]string{"config.mycel": `
service {
  required_version = ">= 3.18, < 4"
}
`})
	if err == nil {
		t.Fatal("< 4 accepted mycel 4.0.0")
	}
}

// The version check has to win over the first thing a newer release added:
// that error says an attribute is unsupported, not that the binary is old,
// which is the whole reason the attribute exists.
func TestTheVersionErrorComesBeforeAnAttributeTheBinaryDoesNotKnow(t *testing.T) {
	running(t, "3.17.0")
	_, err := parseService(t, map[string]string{
		"config.mycel": `
service {
  name             = "orders"
  required_version = ">= 3.99"
  added_in_3_99    = true
}
`,
		"flows.mycel": `
flow "x" {
  something_new = "yes"
}
`})
	if err == nil {
		t.Fatal("parsed")
	}
	if !strings.Contains(err.Error(), "requires mycel >= 3.99") {
		t.Errorf("the error is not about the version:\n%v", err)
	}
}

func TestEveryFilesRequirementHolds(t *testing.T) {
	running(t, "3.18.0")
	_, err := parseService(t, map[string]string{
		"a.mycel": `
service {
  name             = "orders"
  required_version = ">= 3.0"
}
`,
		"b.mycel": `
service {
  required_version = ">= 3.19"
}
`})
	if err == nil || !strings.Contains(err.Error(), ">= 3.19") || !strings.Contains(err.Error(), "b.mycel") {
		t.Fatalf("the second file's requirement was not enforced: %v", err)
	}
}

func TestAnInvalidRequiredVersionNamesWhereItIs(t *testing.T) {
	running(t, "3.18.0")
	for name, value := range map[string]string{
		"not a constraint": `"soon"`,
		"empty":            `""`,
		"not a string":     `3.18`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseService(t, map[string]string{"config.mycel": "service {\n  required_version = " + value + "\n}\n"})
			if err == nil {
				t.Fatalf("required_version = %s was accepted", value)
			}
			if !strings.Contains(err.Error(), "config.mycel:2") || !strings.Contains(err.Error(), "required_version") {
				t.Errorf("the error does not say where: %v", err)
			}
		})
	}
}

// A development build has no version to compare, and refusing every
// configuration with a requirement would make one useless.
func TestADevelopmentBuildSkipsTheCheck(t *testing.T) {
	running(t, "dev")
	if _, err := parseService(t, map[string]string{"config.mycel": "service {\n  required_version = \">= 99\"\n}\n"}); err != nil {
		t.Fatal(err)
	}
}

// The editor parses its buffers, not the disk: the requirement has to be
// enforced there too.
func TestParseSourcesChecksTheRequiredVersion(t *testing.T) {
	running(t, "3.17.0")
	_, err := NewHCLParser().ParseSources(context.Background(), map[string][]byte{
		"/buffer/config.mycel": []byte("service {\n  required_version = \">= 3.18\"\n}\n"),
	})
	if err == nil || !strings.Contains(err.Error(), "requires mycel >= 3.18") {
		t.Fatalf("ParseSources did not check it: %v", err)
	}
}
