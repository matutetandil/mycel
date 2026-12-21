package parser

import (
	"fmt"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/matutetandil/mycel/v3/internal/plugin"
	"github.com/zclconf/go-cty/cty"
)

// RunningVersion is the version of the Mycel binary doing the parsing, which
// service.required_version is checked against. The CLI sets it at startup,
// next to runtime.Version. A value that is not a version ("dev", a build
// without one) skips the check: there is nothing to compare.
var RunningVersion = "dev"

// requiredVersion is one service.required_version found in a file.
type requiredVersion struct {
	constraint string
	set        plugin.ConstraintSet
	where      string // file:line, for the error
}

// requiredVersionSchema is all the pre-pass reads: the attribute, inside the
// service block, and nothing else. PartialContent ignores the rest, so an
// attribute this binary does not know cannot stop the check from running —
// which is the point: the version error has to come before the error about
// the first thing a newer release added.
var (
	serviceOnlySchema = &hcl.BodySchema{
		Blocks: []hcl.BlockHeaderSchema{{Type: "service"}},
	}
	requiredVersionOnlySchema = &hcl.BodySchema{
		Attributes: []hcl.AttributeSchema{{Name: "required_version"}},
	}
)

// requiredVersionsIn returns the service.required_version declared in one
// source. A source that does not parse is skipped: the main parse reports it
// against the file.
func requiredVersionsIn(path string, src []byte) ([]requiredVersion, error) {
	file, diags := hclsyntax.ParseConfig(src, path, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return nil, nil
	}
	content, _, _ := file.Body.PartialContent(serviceOnlySchema)
	var out []requiredVersion
	for _, block := range content.Blocks {
		inner, _, _ := block.Body.PartialContent(requiredVersionOnlySchema)
		attr, ok := inner.Attributes["required_version"]
		if !ok {
			continue
		}
		where := fmt.Sprintf("%s:%d", path, attr.Range.Start.Line)
		constraint, err := parseRequiredVersion(attr.Expr, where)
		if err != nil {
			return nil, err
		}
		out = append(out, constraint)
	}
	return out, nil
}

// parseRequiredVersion reads the attribute's value. It is a literal string:
// the check runs before constants and env() exist, and a requirement that
// depends on the environment would not be one.
func parseRequiredVersion(expr hcl.Expression, where string) (requiredVersion, error) {
	val, diags := expr.Value(nil)
	if diags.HasErrors() || val.IsNull() || !val.Type().Equals(cty.String) {
		return requiredVersion{}, fmt.Errorf("%s: service required_version must be a string such as \">= 3.18, < 4\"", where)
	}
	constraint := strings.TrimSpace(val.AsString())
	if constraint == "" || constraint == "latest" {
		return requiredVersion{}, fmt.Errorf("%s: service required_version is empty; write the versions this configuration needs, such as \">= 3.18, < 4\"", where)
	}
	set, err := plugin.ParseConstraint(constraint)
	if err != nil {
		return requiredVersion{}, fmt.Errorf("%s: service required_version: %w", where, err)
	}
	return requiredVersion{constraint: constraint, set: set, where: where}, nil
}

// checkRequiredVersions refuses a configuration whose required_version the
// running binary does not satisfy. Every declaration has to hold.
func checkRequiredVersions(found []requiredVersion) error {
	if len(found) == 0 {
		return nil
	}
	running, err := plugin.ParseVersion(RunningVersion)
	if err != nil {
		return nil
	}
	for _, rv := range found {
		if !rv.set.Match(running) {
			return fmt.Errorf("this configuration requires mycel %s (service required_version, %s); this is mycel %s — run a release that satisfies it",
				rv.constraint, rv.where, strings.TrimPrefix(RunningVersion, "v"))
		}
	}
	return nil
}

// checkRequiredVersionSources is the pre-pass over a set of sources.
func checkRequiredVersionSources(paths []string, read func(string) ([]byte, error)) error {
	var found []requiredVersion
	for _, path := range paths {
		src, err := read(path)
		if err != nil {
			// Left to the main parse, which reports it against the file.
			continue
		}
		rv, err := requiredVersionsIn(path, src)
		if err != nil {
			return err
		}
		found = append(found, rv...)
	}
	return checkRequiredVersions(found)
}
