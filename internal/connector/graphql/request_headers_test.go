package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/graphql-go/graphql"
)

// #183: a GraphQL flow got the operation's arguments and nothing of the HTTP
// request, while a REST flow reads input.headers.

func askWithHeaders(t *testing.T, port int, query string, variables map[string]interface{}, headers map[string]string) map[string]interface{} {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{"query": query, "variables": variables})
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/graphql", port), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var answer map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	if answer["errors"] != nil {
		t.Fatalf("errors: %v", answer["errors"])
	}
	return answer
}

type seenInputs struct {
	mu   sync.Mutex
	seen map[string]map[string]interface{}
}

func (s *seenInputs) record(name string) HandlerFunc {
	return func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.seen[name] = input
		if name == "createUser" {
			return map[string]interface{}{"id": "1", "name": "ada"}, nil
		}
		return map[string]interface{}{"id": "1", "name": "ada"}, nil
	}
}

func (s *seenInputs) headers(t *testing.T, name string) map[string]interface{} {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.seen[name]["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("%s: input.headers = %#v, want the request's headers", name, s.seen[name]["headers"])
	}
	return h
}

func TestQueriesAndMutationsReadTheRequestHeaders(t *testing.T) {
	c, port := listeningServer(t, servedUsersSDL, false)
	seen := &seenInputs{seen: map[string]map[string]interface{}{}}
	c.RegisterRoute("Query.user", seen.record("user"))
	c.RegisterRoute("Mutation.createUser", seen.record("createUser"))
	startAndWait(t, c, port)

	sent := map[string]string{"User-Agent": "probe/1", "CF-IPCountry": "AR", "Authorization": "Bearer x"}
	askWithHeaders(t, port, `{ user(id: "1") { id } }`, nil, sent)
	askWithHeaders(t, port, `mutation { createUser(name: "ada") { id } }`, nil, sent)

	for _, name := range []string{"user", "createUser"} {
		h := seen.headers(t, name)
		if h["user-agent"] != "probe/1" || h["cf-ipcountry"] != "AR" {
			t.Errorf("%s: headers = %v", name, h)
		}
	}
	// The arguments are still the arguments.
	if seen.seen["user"]["id"] != "1" {
		t.Errorf("id = %v", seen.seen["user"]["id"])
	}
}

func TestAClientCannotSetTheHeadersThroughAVariable(t *testing.T) {
	c, port := listeningServer(t, servedUsersSDL, false)
	seen := &seenInputs{seen: map[string]map[string]interface{}{}}
	c.RegisterRoute("Query.user", seen.record("user"))
	startAndWait(t, c, port)

	askWithHeaders(t, port, `query Q($headers: ID!) { user(id: $headers) { id } }`,
		map[string]interface{}{"headers": "forged"},
		map[string]string{"User-Agent": "probe/1"})

	if h := seen.headers(t, "user"); h["user-agent"] != "probe/1" {
		t.Errorf("headers = %v", h)
	}
}

func TestExposeHeadersNarrowsWhatAGraphQLFlowSees(t *testing.T) {
	c, port := listeningServer(t, servedUsersSDL, false)
	c.config.ExposeHeaders = []string{"cf-ipcountry"}
	seen := &seenInputs{seen: map[string]map[string]interface{}{}}
	c.RegisterRoute("Query.user", seen.record("user"))
	startAndWait(t, c, port)

	askWithHeaders(t, port, `{ user(id: "1") { id } }`, nil,
		map[string]string{"Authorization": "Bearer secret", "Cookie": "s=1", "CF-IPCountry": "AR"})

	h := seen.headers(t, "user")
	if len(h) != 1 || h["cf-ipcountry"] != "AR" {
		t.Errorf("headers = %v, want only cf-ipcountry", h)
	}
}

// An entity flow is called by the router through _entities; it reads the
// request's headers like any query flow, and the representation the router
// sent is not changed by it.
func TestAnEntityFlowReadsTheRequestHeaders(t *testing.T) {
	var got map[string]interface{}
	f := federationWith(t, func(_ context.Context, rep map[string]interface{}) (interface{}, error) {
		got = rep
		return map[string]interface{}{"id": rep["id"], "name": "Lamp"}, nil
	})
	field := f.CreateEntitiesField()
	rep := map[string]interface{}{"__typename": "Product", "id": "p-1"}
	ctx := withInboundHeaders(context.Background(), map[string]interface{}{"x-request-id": "r-1"})
	if _, err := field.Resolve(graphql.ResolveParams{
		Context: ctx,
		Args:    map[string]interface{}{"representations": []interface{}{rep}},
	}); err != nil {
		t.Fatal(err)
	}
	h, _ := got["headers"].(map[string]interface{})
	if h["x-request-id"] != "r-1" || got["id"] != "p-1" {
		t.Errorf("entity input = %v", got)
	}
	if _, touched := rep["headers"]; touched {
		t.Error("the router's representation was changed")
	}
}
