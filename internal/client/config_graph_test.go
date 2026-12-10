package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// gqlgen answers an unknown field with a 422 and the GraphQL error in the
// body: ConfigGraphQL still returns a *ConfigGraphQLError, so the ingest key
// token falls back to a locally generated one on an older server.
func TestConfigGraphQL_GraphQLErrorWithNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Cannot query field \"generateAuthKeyToken\" on type \"Query\".","extensions":{"code":"GRAPHQL_VALIDATION_FAILED"}}],"data":null}`))
	}))
	defer srv.Close()
	c := newTestClient(t, srv, 0)

	err := c.ConfigGraphQL(context.Background(), `query { generateAuthKeyToken }`, nil, "generateAuthKeyToken", nil)
	var gerr *ConfigGraphQLError
	if !errors.As(err, &gerr) || gerr.Code != "GRAPHQL_VALIDATION_FAILED" {
		t.Fatalf("got %T %v, want a *ConfigGraphQLError with its code", err, err)
	}
	tok, err := c.GenerateIngestKeyToken(context.Background())
	if err != nil || len(tok) != len("kf_")+64 {
		t.Fatalf("GenerateIngestKeyToken() = %q, %v; want a local kf_ token", tok, err)
	}
}
