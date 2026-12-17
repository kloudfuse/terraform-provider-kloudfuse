package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestListParserPipelines_PagingThatDoesNotAdvance: an empty page, or a cursor that doesn't move, is an error
// instead of a loop (or a part of the list).
func TestListParserPipelines_PagingThatDoesNotAdvance(t *testing.T) {
	for name, pages := range map[string][]string{
		"empty page":  {`{"data":{"parserPipelines":{"items":[],"nextCursor":"1"}}}`},
		"same cursor": {`{"data":{"parserPipelines":{"items":[{"id":"a","name":"a"}],"nextCursor":"1"}}}`, `{"data":{"parserPipelines":{"items":[{"id":"b","name":"b"}],"nextCursor":"1"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls >= 5 {
					t.Fatal("still paging")
				}
				_, _ = w.Write([]byte(pages[min(calls, len(pages)-1)]))
				calls++
			}))
			defer srv.Close()
			c, err := New(Config{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.ListParserPipelines(context.Background()); err == nil || !strings.Contains(err.Error(), "didn't advance") {
				t.Fatalf("err = %v, want the paging error", err)
			}
		})
	}
}
