package request

import (
	"context"
	"net/http"
	"net/url"

	"github.com/lxc/incus/v6/shared/api"
	"github.com/lxc/incus/v6/shared/logger"
	"github.com/lxc/incus/v6/shared/util"
)

// ProjectParam returns the project query parameter from the given request or "default" if parameter is not set.
func ProjectParam(request *http.Request) string {
	projectParam := QueryParam(request, "project")
	if projectParam == "" {
		projectParam = api.ProjectDefaultName
	}

	return projectParam
}

// parsedQuery holds a query string and the result of parsing it.
type parsedQuery struct {
	raw    string
	values url.Values
	err    error
}

// WithQuery returns a context holding the parsed query string, so that it is only parsed once per request.
func WithQuery(ctx context.Context, rawQuery string) context.Context {
	values, err := url.ParseQuery(rawQuery)

	return context.WithValue(ctx, CtxQuery, &parsedQuery{raw: rawQuery, values: values, err: err})
}

// Query returns the query parameters directly from the URL, the result must not be modified.
func Query(request *http.Request) (url.Values, error) {
	if request.URL == nil {
		return url.Values{}, nil
	}

	// Only use the parsed query string if the request still has the same one.
	parsed, ok := request.Context().Value(CtxQuery).(*parsedQuery)
	if ok && parsed.raw == request.URL.RawQuery {
		return parsed.values, parsed.err
	}

	return url.ParseQuery(request.URL.RawQuery)
}

// QueryParam extracts the given query parameter directly from the URL, never from an
// encoded body.
func QueryParam(request *http.Request, key string) string {
	values, err := Query(request)
	if err != nil {
		logger.Warnf("Failed to parse query string %q: %v", util.RedactURL(request.URL.RawQuery), err)
		return ""
	}

	return values.Get(key)
}
