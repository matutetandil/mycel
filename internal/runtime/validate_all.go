package runtime

import (
	"github.com/matutetandil/mycel/v3/internal/parser"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// ValidateAll runs every configuration check and returns everything wrong.
//
// One list, used by `mycel validate` and by the runtime, so the two cannot come
// to disagree about what is checked — a configuration that passes validate and
// then refuses to start is worse than either outcome on its own.
//
// Every check is run: they grew one at a time, each returning as soon as it
// found something, so a configuration wrong in three ways took three runs to
// find out. That is the experience each check avoids inside itself, and they
// recreated it between them.
func ValidateAll(config *parser.Configuration, reg *schema.Registry) []error {
	var errs []error
	for _, check := range Checks(config, reg) {
		errs = append(errs, check.Errors...)
	}
	return errs
}

// Check is one named group of problems, so a caller can say how many of what
// kind it found.
type Check struct {
	Kind   string
	Errors []error
}

// Checks runs everything and returns the results grouped by kind.
func Checks(config *parser.Configuration, reg *schema.Registry) []Check {
	return []Check{
		// Every flow's "from" block against its source connector's schema, so
		// a missing required parameter fails here rather than surfacing later
		// as a confusing runtime error.
		{"flow", ValidateFlowSchemas(config, reg)},
		// A duration that cannot be read is discarded at the point of use, so
		// a cache that meant to last five minutes lasts however long the
		// connector defaults to.
		{"duration", ValidateFlowDurations(config)},
		// Three words are implemented for a step's on_error and anything else
		// fails the flow, which is the opposite of what most of them read as.
		// And a step that calls a flow: one that does not exist, or carrying
		// attributes only the other kind of step reads.
		{"step", append(append(ValidateStepErrorHandling(config), ValidateFlowSteps(config)...), ValidateStepTimeouts(config)...)},
		// A type a flow validates against, and a flow an aspect invokes: the
		// first is a 500 on the first request, the second a warning per
		// message and an aspect that does nothing.
		{"type reference", ValidateTypeReferences(config)},
		{"aspect flow reference", ValidateAspectFlowReferences(config)},
		// A flow with no source, no schedule and no caller never runs, and
		// start refuses it; one that something calls is an internal flow.
		{"flow trigger", ValidateFlowTriggers(config)},
		// A validator a type names but nothing declares is not a failure at
		// run time: the rule is skipped, so the field goes unvalidated.
		{"validator reference", ValidateValidatorReferences(config)},
		// A destination naming a facet nobody declared is skipped on every
		// message; a facet no destination names can never be committed, so it
		// reads as changed for ever and no duplicate is ever dropped.
		{"dedupe facet", ValidateDedupeFacets(config)},
		// Names repeated inside a flow, where something is keyed by them: the
		// second silently overwrites the first.
		{"duplicate name", ValidateUniqueInnerNames(config)},
		// A connector named by a block other than from/to was checked by
		// nobody: depending on the block it was refused, or failed on the
		// first request, or silently did nothing at all for ever.
		{"connector reference", ValidateConnectorReferences(config)},
		// A cache key is a template, and one written as CEL is used verbatim:
		// every request shares one entry and gets the first record back.
		{"cache key", ValidateCacheKeys(config)},
		// A subscription selection that is not one subscription to its field
		// is refused by the remote server on every connect, retried for ever;
		// one written where no subscription client reads it does nothing.
		{"subscription selection", ValidateSubscriptionSelections(config)},
		// A GraphQL field's declared arguments: on a source that is not a
		// GraphQL server, with a type nothing declares, a default that does
		// not fit, or on a field a schema file already declares.
		{"flow args", ValidateFlowArgs(config)},
		// A hook naming a flow that does not exist would otherwise surface as
		// a line in a log during whatever the hook was meant to catch.
		{"auth hook", ValidateAuthHooks(config)},
		// Servers on one port: rest and graphql share a listener only if their
		// routes do not collide, and every other server needs a port of its
		// own. Either way the service would otherwise fail to start.
		{"server port", ValidateServerPorts(config)},
		// And each connector's settings against the words that connector
		// accepts, so a misspelt auth type is caught here rather than by
		// whoever wonders why every request comes back unauthorised.
		{"connector", ValidateConnectorSchemas(config, reg)},
	}
}
