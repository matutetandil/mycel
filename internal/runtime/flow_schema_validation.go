package runtime

import (
	"fmt"
	"sort"
	"strings"

	"github.com/matutetandil/mycel/v3/internal/aspect"
	"github.com/matutetandil/mycel/v3/internal/auth"
	"github.com/matutetandil/mycel/v3/internal/flow"
	"github.com/matutetandil/mycel/v3/internal/parser"
	"github.com/matutetandil/mycel/v3/pkg/schema"
)

// ValidateFlowSchemas checks every flow's "from" block against the source schema
// declared by its connector. Connectors describe which flow parameters they need
// (see ConnectorSchemaProvider.SourceSchema); until now that contract was only
// consumed by the IDE engine, so a REST flow missing its "operation" reached the
// runtime and failed later with an unrelated error — or silently registered a
// handler for the empty operation.
//
// Only attributes marked Required are enforced. Connectors that default a
// parameter (message queues default "operation" to the catch-all "*") declare it
// optional and are left alone.
//
// Returns one error per offending flow, sorted by flow name for stable output.
// Connectors with no registered schema (plugins, custom types) are skipped.
func ValidateFlowSchemas(config *parser.Configuration, reg *schema.Registry) []error {
	if config == nil || reg == nil {
		return nil
	}

	// Index connectors by name so each flow can resolve its source type/driver.
	byName := make(map[string]*connectorRef, len(config.Connectors))
	for _, c := range config.Connectors {
		if c == nil {
			continue
		}
		byName[c.Name] = &connectorRef{Type: c.Type, Driver: c.Driver}
	}

	var errs []error
	for _, f := range config.Flows {
		if f == nil || f.From == nil || f.From.GetConnector() == "" {
			continue
		}

		ref, ok := byName[f.From.GetConnector()]
		if !ok {
			// Unknown connector: registerFlows reports this with a better message.
			continue
		}

		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			continue
		}

		src := provider.SourceSchema()
		if src == nil {
			continue
		}

		var missing []string
		for _, attr := range src.Attrs {
			if !attr.Required {
				continue
			}
			if !hasParam(f.From.ConnectorParams, attr.Name) {
				missing = append(missing, attr.Name)
			}
		}
		if len(missing) == 0 {
			continue
		}

		sort.Strings(missing)
		errs = append(errs, fmt.Errorf(
			"flow %q: from block is missing %s required by connector %q (%s)",
			f.Name, quoteList(missing), f.From.GetConnector(), describeType(ref),
		))
	}

	errs = append(errs, validateDestinations(config, reg, byName)...)
	errs = append(errs, validateRequestHeaders(config, reg, byName)...)
	errs = append(errs, validateRawQueries(config, reg, byName)...)
	errs = append(errs, validateWritePolicy(config, reg, byName)...)
	errs = append(errs, validatePipelines(config, reg, byName)...)
	errs = append(errs, validateCELParams(config, byName)...)

	sort.Slice(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	return errs
}

// validateDestinations checks every destination against its connector's target
// schema.
//
// Only "one of these has to be there" is enforced, which is what a destination
// schema has to say: the rest is open, because a `to` block carries
// connector-specific parameters no schema enumerates. That openness is why a
// misspelt attribute is swept up and ignored — and why a database destination
// that named no table produced a SQL syntax error at the first request instead
// of a word at startup.
func validateDestinations(
	config *parser.Configuration,
	reg *schema.Registry,
	byName map[string]*connectorRef,
) []error {
	var errs []error

	check := func(flowName string, to *flow.ToConfig) {
		if to == nil || to.Connector == "" {
			return
		}
		// A transaction says what it writes in its own statements.
		if to.Transaction != nil {
			return
		}

		ref, known := byName[to.Connector]
		if !known {
			return
		}
		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			return
		}
		target := provider.TargetSchema()
		if target == nil {
			return
		}

		for _, group := range target.RequiredOneOf {
			satisfied := false
			for _, name := range group {
				if hasParam(to.ConnectorParams, name) {
					satisfied = true
					break
				}
			}
			if satisfied {
				continue
			}
			errs = append(errs, fmt.Errorf(
				"flow %q: to block names connector %q (%s) and says nothing about what to write to — "+
					"give it one of %s",
				flowName, to.Connector, describeType(ref), quoteList(group),
			))
		}
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		check(f.Name, f.To)
		for _, to := range f.MultiTo {
			check(f.Name, to)
		}
	}

	return errs
}

// validateWritePolicy refuses conflict_key / on_conflict / ttl on a
// destination whose connector does nothing with them.
//
// These say something about the record rather than about its contents — which
// fields identify it, what to do when the store already holds it, how long it
// stays — and a store has to be able to act on that. Mongo resolves the
// conflict itself and expires the record through a TTL index; a SQL table does
// neither, and `to` is an open block, so the attribute would be swept into the
// connector params and ignored. That is the failure this refuses: a flow whose
// file says "last write per SKU, kept for a month" quietly appending a row per
// message, forever.
//
// A connector declares it honours them by naming them in its target schema. A
// connector with no schema at all (a plugin) is left alone.
func validateWritePolicy(
	config *parser.Configuration,
	reg *schema.Registry,
	byName map[string]*connectorRef,
) []error {
	var errs []error

	// Written in the order a person reads them.
	policy := []string{"conflict_key", "on_conflict", "ttl"}

	honoured := func(connName, attrName string) (bool, *connectorRef, bool) {
		ref, known := byName[connName]
		if !known {
			return false, nil, false
		}
		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			return false, ref, false
		}
		target := provider.TargetSchema()
		if target == nil {
			return false, ref, false
		}
		for _, attr := range target.Attrs {
			if attr.Name == attrName {
				return true, ref, true
			}
		}
		return false, ref, true
	}

	check := func(owner, where, connName string, declared func(string) bool) {
		for _, attrName := range policy {
			if !declared(attrName) {
				continue
			}
			ok, ref, known := honoured(connName, attrName)
			if ok || !known {
				continue
			}
			errs = append(errs, fmt.Errorf(
				"%s: %s sets %q but connector %q (%s) cannot act on it — "+
					"a destination resolves conflicts and expires records only where its store does "+
					"(mongodb today); for SQL, write the upsert as a query and let the database expire rows",
				owner, where, attrName, connName, describeType(ref),
			))
		}
	}

	fromParams := func(params map[string]interface{}) func(string) bool {
		return func(name string) bool {
			_, ok := params[name]
			return ok
		}
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)
		if f.To != nil {
			check(owner, "to block", f.To.Connector, fromParams(f.To.ConnectorParams))
		}
		for i, to := range f.MultiTo {
			if to != nil {
				check(owner, fmt.Sprintf("to block #%d", i+1), to.Connector, fromParams(to.ConnectorParams))
			}
		}
	}

	// An aspect's action writes the same way a destination does, and is where
	// an archive of what arrived is usually written from.
	for _, asp := range config.Aspects {
		if asp == nil || asp.Action == nil || asp.Action.Connector == "" {
			continue
		}
		action := asp.Action
		check(fmt.Sprintf("aspect %q", asp.Name), "action", action.Connector, func(name string) bool {
			switch name {
			case "conflict_key":
				return len(action.ConflictKey) > 0
			case "on_conflict":
				return action.OnConflict != ""
			case "ttl":
				return action.TTL != ""
			}
			return false
		})
	}

	return errs
}

// validateRequestHeaders refuses a `headers` attribute on a step or a
// destination whose connector sends none.
//
// `headers` is read by the connectors that build an HTTP request — http and
// the graphql client — and by nothing else. A `to` and a `step` are open
// blocks, so on a database connector the attribute would be swept into the
// connector params and ignored, which is exactly what this attribute used to
// do everywhere: parsed, stored, read by nobody, and `mycel validate` said
// nothing. A connector says it honours the attribute by declaring it in its
// target schema; one with no schema at all (a plugin) is left alone.
func validateRequestHeaders(
	config *parser.Configuration,
	reg *schema.Registry,
	byName map[string]*connectorRef,
) []error {
	var errs []error

	check := func(owner, where, connName string, params map[string]interface{}) {
		if _, declared := params["headers"]; !declared {
			return
		}
		ref, known := byName[connName]
		if !known {
			return
		}
		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			return
		}
		if target := provider.TargetSchema(); target != nil {
			for _, attr := range target.Attrs {
				if attr.Name == "headers" {
					return
				}
			}
		}
		errs = append(errs, fmt.Errorf(
			"%s: %s sets \"headers\" but connector %q (%s) sends no request headers — "+
				"the attribute is honoured by http, graphql client and soap connectors only",
			owner, where, connName, describeType(ref),
		))
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)
		for _, step := range f.Steps {
			if step != nil {
				check(owner, fmt.Sprintf("step %q", step.Name), step.Connector, step.ConnectorParams)
			}
		}
		for _, enrich := range f.Enrichments {
			if enrich != nil {
				check(owner, fmt.Sprintf("enrich %q", enrich.Name), enrich.Connector, enrich.ConnectorParams)
			}
		}
		if f.To != nil {
			check(owner, "to block", f.To.Connector, f.To.ConnectorParams)
		}
		for i, to := range f.MultiTo {
			if to != nil {
				check(owner, fmt.Sprintf("to block #%d", i+1), to.Connector, to.ConnectorParams)
			}
		}
	}

	// A saga's actions and a state machine's transition actions make the same
	// call a step does, and declare headers in their own shape.
	headersOf := func(h map[string]interface{}) map[string]interface{} {
		if len(h) == 0 {
			return nil
		}
		return map[string]interface{}{"headers": h}
	}
	for _, sg := range config.Sagas {
		if sg == nil {
			continue
		}
		owner := fmt.Sprintf("saga %q", sg.Name)
		for _, step := range sg.Steps {
			if step == nil {
				continue
			}
			if step.Action != nil {
				check(owner, fmt.Sprintf("action of step %q", step.Name), step.Action.Connector, headersOf(step.Action.Headers))
			}
			if step.Compensate != nil {
				check(owner, fmt.Sprintf("compensate of step %q", step.Name), step.Compensate.Connector, headersOf(step.Compensate.Headers))
			}
		}
		if sg.OnComplete != nil {
			check(owner, "on_complete", sg.OnComplete.Connector, headersOf(sg.OnComplete.Headers))
		}
		if sg.OnFailure != nil {
			check(owner, "on_failure", sg.OnFailure.Connector, headersOf(sg.OnFailure.Headers))
		}
	}
	for _, sm := range config.StateMachines {
		if sm == nil {
			continue
		}
		owner := fmt.Sprintf("state_machine %q", sm.Name)
		for _, state := range sm.States {
			if state == nil {
				continue
			}
			for event, tr := range state.Transitions {
				if tr != nil && tr.Action != nil {
					check(owner, fmt.Sprintf("action of transition %q", event), tr.Action.Connector, headersOf(tr.Action.Headers))
				}
			}
		}
	}

	// A named transform carries enrichments too, in its own shape.
	for _, tr := range config.Transforms {
		if tr == nil {
			continue
		}
		owner := fmt.Sprintf("transform %q", tr.Name)
		for _, enrich := range tr.Enrichments {
			if enrich == nil || len(enrich.Headers) == 0 {
				continue
			}
			check(owner, fmt.Sprintf("enrich %q", enrich.Name), enrich.Connector,
				map[string]interface{}{"headers": enrich.Headers})
		}
	}

	return errs
}

// connectorRef is the minimal connector identity needed for a schema lookup.
type connectorRef struct {
	Type   string
	Driver string
}

// describeType renders "type" or "type/driver" for error messages.
func describeType(ref *connectorRef) string {
	if ref.Driver != "" {
		return ref.Type + "/" + ref.Driver
	}
	return ref.Type
}

// hasParam reports whether params holds a non-empty value for name.
// A present-but-blank attribute (operation = "") counts as missing: it is a
// typo, not a deliberate catch-all.
func hasParam(params map[string]interface{}, name string) bool {
	v, ok := params[name]
	if !ok || v == nil {
		return false
	}
	if s, isStr := v.(string); isStr {
		return strings.TrimSpace(s) != ""
	}
	return true
}

// quoteList renders attribute names as `"a"` or `"a", "b"`.
func quoteList(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	if len(quoted) == 1 {
		return "attribute " + quoted[0]
	}
	return "attributes " + strings.Join(quoted, ", ")
}

// ValidateAspects checks aspects the same way startup does.
//
// runtime.New registers every aspect and fails if one is malformed — an action
// naming neither a connector nor a flow, for instance. `mycel validate` builds
// no runtime, so it never reached that check: a config could pass validate and
// then refuse to start, which is the gap validate exists to close.
//
// Deliberately calls the same registry the runtime uses rather than
// reimplementing the rules, so the two cannot drift.
func ValidateAspects(config *parser.Configuration) error {
	if config == nil || len(config.Aspects) == 0 {
		return nil
	}
	return aspect.NewRegistry().RegisterAll(config.Aspects)
}

// ValidateAuthHooks checks that every flow an auth hook names exists.
//
// A hook is invoked at a moment nobody is watching — somebody signing in, an
// account being registered — so a misspelled flow name would otherwise surface
// as a line in a log during whatever the hook was meant to prevent. Checked
// where the flows themselves are, so `mycel validate` refuses it before a
// deployment rather than after.
func ValidateAuthHooks(config *parser.Configuration) []error {
	if config == nil || config.Auth == nil || config.Auth.Hooks == nil {
		return nil
	}

	known := make(map[string]bool, len(config.Flows))
	for _, f := range config.Flows {
		if f != nil {
			known[f.Name] = true
		}
	}

	// Every event, from the list the auth package itself checks against: a
	// copy of it here left on_password_reset out.
	var errs []error
	for _, event := range auth.HookEvents {
		hook := config.Auth.Hooks.HookFor(event)
		if hook == nil || hook.Flow == "" {
			continue
		}
		if !known[hook.Flow] {
			errs = append(errs, fmt.Errorf("auth hook %s names flow %q, which no flow block declares",
				event, hook.Flow))
		}
	}
	return errs
}

// validateRawQueries refuses a `query` on a step, a destination or a
// coordinate preflight whose connector does not run SQL (#140).
//
// `query` is raw SQL, run by the postgres, mysql and sqlite connectors. The
// blocks that carry it are open, so on any other connector it was accepted and
// then misused: the step handed it over as SQL with no target, and a GraphQL
// client — which executes the target — posted an empty document and got
// "Syntax Error: Unexpected <EOF>" back. A destination dropped it and wrote
// the payload as if nothing had been asked. A connector says it runs SQL by
// declaring `query` in its target schema; a profiled connector, whose backend
// is chosen at run time, and one with no schema (a plugin) are left alone.
func validateRawQueries(
	config *parser.Configuration,
	reg *schema.Registry,
	byName map[string]*connectorRef,
) []error {
	var errs []error

	check := func(owner, where, connName, query string) {
		if query == "" {
			return
		}
		ref, known := byName[connName]
		if !known || ref.Type == "profiled" {
			return
		}
		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			return
		}
		if target := provider.TargetSchema(); target != nil {
			for _, attr := range target.Attrs {
				if attr.Name == "query" {
					return
				}
			}
		}
		errs = append(errs, fmt.Errorf(
			"%s: %s sets \"query\" but connector %q (%s) does not run SQL — "+
				"\"query\" is raw SQL for postgres, mysql and sqlite connectors; %s",
			owner, where, connName, describeType(ref), queryHint(ref),
		))
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)
		for _, step := range f.Steps {
			if step != nil {
				check(owner, fmt.Sprintf("step %q", step.Name), step.Connector, step.GetQuery())
			}
		}
		if f.To != nil {
			check(owner, "to block", f.To.Connector, f.To.GetQuery())
		}
		for i, to := range f.MultiTo {
			if to != nil {
				check(owner, fmt.Sprintf("to block #%d", i+1), to.Connector, to.GetQuery())
			}
		}
		if f.Coordinate != nil && f.Coordinate.Preflight != nil {
			pf := f.Coordinate.Preflight
			check(owner, "coordinate preflight", pf.Connector, pf.Query)
		}
	}
	return errs
}

// queryHint says what to write instead, for the connectors people reach for.
func queryHint(ref *connectorRef) string {
	switch ref.Type {
	case "graphql":
		return "for a graphql client put the document in \"operation\" and its variables in \"params\""
	case "http", "rest":
		return "for an http client use \"operation\" (\"GET /path\")"
	case "database":
		if ref.Driver == "mongodb" {
			return "for mongodb name the collection in \"target\" and filter with \"params\" (or \"query_filter\" on a destination)"
		}
	}
	return "use \"operation\" or \"target\" as this connector reads them"
}

// validatePipelines checks every aggregation pipeline (#190): the connector
// has to run one (mongodb declares `pipeline`), the stages have the shape the
// server takes, nothing beside it says to do something else, and a step's
// ":name" placeholders are all defined by its params — a step's params are
// known here, so a misspelt name is caught before the first run rather than
// at three in the morning.
func validatePipelines(
	config *parser.Configuration,
	reg *schema.Registry,
	byName map[string]*connectorRef,
) []error {
	var errs []error

	// Attributes that describe a different operation on the same block.
	conflicting := []string{"query", "operation", "query_filter", "update", "conflict_key", "on_conflict", "ttl"}

	runsPipelines := func(connName string) (bool, *connectorRef) {
		ref, known := byName[connName]
		if !known || ref.Type == "profiled" {
			return true, ref
		}
		provider := reg.Lookup(ref.Type, ref.Driver)
		if provider == nil {
			return true, ref
		}
		if target := provider.TargetSchema(); target != nil {
			for _, attr := range target.Attrs {
				if attr.Name == "pipeline" {
					return true, ref
				}
			}
		}
		return false, ref
	}

	check := func(owner, where, connName string, params map[string]interface{}, declared map[string]interface{}, checkNames bool) {
		raw, has := declared["pipeline"]
		if !has {
			return
		}
		if ok, ref := runsPipelines(connName); !ok {
			errs = append(errs, fmt.Errorf(
				"%s: %s sets \"pipeline\" but connector %q (%s) does not run aggregation pipelines — mongodb does",
				owner, where, connName, describeType(ref)))
			return
		}
		for _, attr := range conflicting {
			if _, set := declared[attr]; set {
				errs = append(errs, fmt.Errorf(
					"%s: %s sets both \"pipeline\" and %q; the pipeline says everything the read does — drop %q",
					owner, where, attr, attr))
			}
		}
		stages, err := pipelineStages(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", owner, where, err))
			return
		}
		if !checkNames {
			return
		}
		for _, name := range pipelinePlaceholders(stages) {
			if _, ok := params[name]; !ok {
				errs = append(errs, fmt.Errorf(
					"%s: %s: pipeline refers to :%s, which its params do not define", owner, where, name))
			}
		}
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)
		for _, step := range f.Steps {
			if step == nil || step.Connector == "" {
				continue
			}
			check(owner, fmt.Sprintf("step %q", step.Name), step.Connector, step.GetParams(), step.ConnectorParams, true)
		}
		if f.To != nil {
			// A destination's ":name" can also come from the request, which
			// is not known here.
			check(owner, "to block", f.To.Connector, f.To.GetParams(), f.To.ConnectorParams, false)
		}
		for i, to := range f.MultiTo {
			if to == nil {
				continue
			}
			if _, has := to.ConnectorParams["pipeline"]; has {
				errs = append(errs, fmt.Errorf(
					"%s: to block #%d sets \"pipeline\", which reads, but the flow has several destinations and those are written — run the pipeline in a step",
					owner, i+1))
			}
		}
	}
	return errs
}

// validateCELParams checks cel_params (#191): every value is a CEL
// expression, so it is written as a string; a name is not given twice, in
// params and in cel_params; and a destination carries them only where they
// are read — a read (a raw query's parameters, a search body, a pipeline).
// On a destination that writes nothing reads them, and a file saying "since
// yesterday" would write with no window at all.
func validateCELParams(config *parser.Configuration, byName map[string]*connectorRef) []error {
	var errs []error

	check := func(owner, where string, params, celParams map[string]interface{}) {
		names := make([]string, 0, len(celParams))
		for name := range celParams {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if _, isText := celParams[name].(string); !isText {
				errs = append(errs, fmt.Errorf(
					"%s: %s: cel_params %s is not an expression; every value in cel_params is CEL, written as a string — a constant goes in params",
					owner, where, name))
			}
			if _, both := params[name]; both {
				errs = append(errs, fmt.Errorf(
					"%s: %s: %s is in both params and cel_params; give it once", owner, where, name))
			}
		}
	}

	for _, f := range config.Flows {
		if f == nil {
			continue
		}
		owner := fmt.Sprintf("flow %q", f.Name)
		for _, step := range f.Steps {
			if step == nil {
				continue
			}
			if cel := step.GetCELParams(); len(cel) > 0 {
				check(owner, fmt.Sprintf("step %q", step.Name), step.GetParams(), cel)
			}
		}
		if f.To != nil {
			if cel := f.To.GetCELParams(); len(cel) > 0 {
				check(owner, "to block", f.To.GetParams(), cel)
				sourceType := ""
				if f.From != nil {
					if ref, ok := byName[f.From.GetConnector()]; ok {
						sourceType = ref.Type
					}
				}
				if !resolveIntent(f, sourceType).IsRead() {
					errs = append(errs, fmt.Errorf(
						"%s: to block sets cel_params, which a destination reads only when the flow reads (a query's parameters, a search body, a pipeline); this flow writes — compute the values in the transform",
						owner))
				}
			}
		}
		for i, to := range f.MultiTo {
			if to != nil && len(to.GetCELParams()) > 0 {
				errs = append(errs, fmt.Errorf(
					"%s: to block #%d sets cel_params, which a destination reads only when the flow reads; with several destinations the flow writes — compute the values in the transform",
					owner, i+1))
			}
		}
	}
	return errs
}
