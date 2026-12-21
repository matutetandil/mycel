package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// #182: the service-wide limit reached REST only, so a GraphQL mutation that
// takes no login accepted any number of requests.
func TestTheServiceWideLimitAppliesToGraphQL(t *testing.T) {
	c, port := listeningServer(t, servedUsersSDL, false)
	limiter := ratelimit.New(&ratelimit.Config{Enabled: true, RequestsPerSecond: 1, Burst: 3, KeyExtractor: "ip"})
	defer limiter.Close()
	c.SetRateLimiter(limiter)

	ran := 0
	c.RegisterRoute("Mutation.createUser", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		ran++
		return map[string]interface{}{"id": "1", "name": input["name"]}, nil
	})
	startAndWait(t, c, port)

	post := func() *http.Response {
		body, _ := json.Marshal(map[string]interface{}{"query": `mutation { createUser(name: "ada") { id } }`})
		req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/graphql", port), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://app.example")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	refused := 0
	var last *http.Response
	for i := 0; i < 10; i++ {
		resp := post()
		if resp.StatusCode == http.StatusTooManyRequests {
			refused++
			if last != nil {
				last.Body.Close()
			}
			last = resp
			continue
		}
		resp.Body.Close()
	}
	if refused < 7 {
		t.Fatalf("%d of 10 refused with a burst of 3, want at least 7", refused)
	}
	if ran > 3 {
		t.Errorf("the flow ran %d times; refused requests must not reach it", ran)
	}
	defer last.Body.Close()

	var answer GraphQLResponse
	if err := json.NewDecoder(last.Body).Decode(&answer); err != nil {
		t.Fatalf("the refusal is not a GraphQL response: %v", err)
	}
	if len(answer.Errors) != 1 || answer.Errors[0].Extensions["code"] != "RATE_LIMITED" {
		t.Errorf("refusal = %+v, want one error with code RATE_LIMITED", answer.Errors)
	}
	if last.Header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	if last.Header.Get("Access-Control-Allow-Origin") == "" {
		t.Error("the refusal carries no CORS headers, so a browser cannot read it")
	}
}

func TestAGraphQLServerWithoutALimiterIsUnlimited(t *testing.T) {
	c, port := listeningServer(t, servedUsersSDL, false)
	c.RegisterRoute("Query.users", func(ctx context.Context, input map[string]interface{}) (interface{}, error) {
		return []interface{}{}, nil
	})
	startAndWait(t, c, port)
	for i := 0; i < 20; i++ {
		if answer := askOverTheWire(t, port, `{ users { id } }`); answer["errors"] != nil {
			t.Fatalf("request %d: %v", i, answer["errors"])
		}
	}
}
