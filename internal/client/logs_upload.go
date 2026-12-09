package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
)

// Upload is a file sent with a GraphQL mutation as an Upload variable.
type Upload struct {
	// Variable is the variable's path in the request's variables, with dots
	// between levels: "file", or "editInfo.file".
	Variable string
	// Filename is the file part's filename.
	Filename string
	Content  []byte
}

// LogsGraphQLUpload runs a mutation with files on logs-query-service, as a
// GraphQL multipart request (github.com/jaydenseric/graphql-multipart-request-spec):
// an "operations" part with the query and the variables, each upload's
// variable set to null; a "map" part pointing each file part at its
// variable; then one part per file, named "0", "1", ... It's a write: sent
// with the managed-by header, and only retried on 429, as a JSON mutation is.
// Errors are returned as LogsGraphQL returns them.
func (c *Client) LogsGraphQLUpload(ctx context.Context, query string, vars map[string]any, files []Upload, field string, out any) error {
	ops := map[string]any{"query": query}
	v := vars
	fileMap := map[string][]string{}
	for i, f := range files {
		var err error
		if v, err = withNullAt(v, strings.Split(f.Variable, ".")); err != nil {
			return err
		}
		fileMap[strconv.Itoa(i)] = []string{"variables." + f.Variable}
	}
	if len(v) > 0 {
		ops["variables"] = v
	}
	opsJSON, err := json.Marshal(ops)
	if err != nil {
		return fmt.Errorf("encoding request body: %w", err)
	}
	mapJSON, err := json.Marshal(fileMap)
	if err != nil {
		return fmt.Errorf("encoding request body: %w", err)
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("operations", string(opsJSON)); err != nil {
		return err
	}
	if err := w.WriteField("map", string(mapJSON)); err != nil {
		return err
	}
	for i, f := range files {
		part, err := w.CreateFormFile(strconv.Itoa(i), f.Filename)
		if err != nil {
			return err
		}
		if _, err := part.Write(f.Content); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	var resp graphQLResponse
	headers := map[string]string{"Content-Type": w.FormDataContentType()}
	ctx = context.WithValue(ctx, longRequestKey{}, true)
	err = c.doPayload(ctx, http.MethodPost, LogsGraphQLPath, nil, headers, buf.Bytes(), &resp, c.maxRetries, false)
	return resp.result(err, field, out)
}

// withNullAt returns a copy of vars with the value at path set to null,
// copying each map on the way (the caller's maps aren't changed).
func withNullAt(vars map[string]any, path []string) (map[string]any, error) {
	out := make(map[string]any, len(vars)+1)
	for k, val := range vars {
		out[k] = val
	}
	if len(path) == 1 {
		out[path[0]] = nil
		return out, nil
	}
	var inner map[string]any
	switch cur := out[path[0]].(type) {
	case nil:
		inner = map[string]any{}
	case map[string]any:
		inner = cur
	default:
		return nil, fmt.Errorf("upload variable %s: %T isn't an object", path[0], cur)
	}
	sub, err := withNullAt(inner, path[1:])
	if err != nil {
		return nil, err
	}
	out[path[0]] = sub
	return out, nil
}
