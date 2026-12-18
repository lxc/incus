package response

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	incus "github.com/lxc/incus/v7/client"
	clusterRequest "github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/request"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/tcp"
	"github.com/lxc/incus/v7/shared/util"
)

var debug bool

// Init sets the debug variable to the provided value.
func Init(d bool) {
	debug = d
}

// Response represents an API response.
type Response interface {
	Render(w http.ResponseWriter) error
	String() string
	Code() int
}

// DevIncus response.
type devIncusResponse struct {
	content     any
	code        int
	contentType string
	headers     map[string]string
}

// Render writes the response to the provided http.ResponseWriter.
func (r *devIncusResponse) Render(w http.ResponseWriter) error {
	var err error

	if r.headers != nil {
		for h, v := range r.headers {
			w.Header().Set(h, v)
		}
	}

	if r.code != http.StatusOK {
		http.Error(w, fmt.Sprintf("%s", r.content), r.code)
	} else if r.contentType == "json" {
		w.Header().Set("Content-Type", "application/json")

		var debugLogger logger.Logger
		if debug {
			debugLogger = logger.Logger(logger.Log)
		}

		err = localUtil.WriteJSON(w, r.content, debugLogger)
	} else if r.contentType != "websocket" {
		w.Header().Set("Content-Type", "application/octet-stream")

		_, err = fmt.Fprint(w, r.content.(string))
	}

	if err != nil {
		return err
	}

	return nil
}

func (r *devIncusResponse) String() string {
	if r.code == http.StatusOK {
		return "success"
	}

	return "failure"
}

// Code returns the HTTP code.
func (r *devIncusResponse) Code() int {
	return r.code
}

// DevIncusErrorResponse returns an error response. If rawResponse is true, a api.ResponseRaw will be sent instead of a minimal devIncusResponse.
func DevIncusErrorResponse(err error, rawResponse bool) Response {
	if rawResponse {
		return SmartError(err)
	}

	code, ok := api.StatusErrorMatch(err)
	if ok {
		return &devIncusResponse{content: err.Error(), code: code, contentType: "raw"}
	}

	return &devIncusResponse{content: err.Error(), code: http.StatusInternalServerError, contentType: "raw"}
}

// DevIncusResponse represents a devIncusResponse. If rawResponse is true, a api.ResponseRaw will be sent instead of a minimal devIncusResponse.
func DevIncusResponse(code int, content any, contentType string, rawResponse bool) Response {
	if rawResponse {
		return SyncResponse(true, content)
	}

	return &devIncusResponse{content: content, code: code, contentType: contentType}
}

// DevIncusResponseHeaders returns a new devIncusResponse with headers.
func DevIncusResponseHeaders(code int, content any, contentType string, rawResponse bool, headers map[string]string) Response {
	if rawResponse {
		return SyncResponseHeaders(true, content, headers)
	}

	return &devIncusResponse{content: content, code: code, contentType: contentType, headers: headers}
}

// Sync response.
type syncResponse struct {
	success   bool
	etag      any
	metadata  any
	location  string
	code      int
	headers   map[string]string
	plaintext bool
	compress  bool
}

// EmptySyncResponse represents an empty syncResponse.
var EmptySyncResponse = &syncResponse{success: true, metadata: make(map[string]any)}

// SyncResponse returns a new syncResponse with the success and metadata fields
// set to the provided values.
func SyncResponse(success bool, metadata any) Response {
	return &syncResponse{success: success, metadata: metadata}
}

// SyncResponseETag returns a new syncResponse with an etag.
func SyncResponseETag(success bool, metadata any, etag any) Response {
	return &syncResponse{success: success, metadata: metadata, etag: etag}
}

// SyncResponseLocation returns a new syncResponse with a location.
func SyncResponseLocation(success bool, metadata any, location string) Response {
	return &syncResponse{success: success, metadata: metadata, location: location}
}

// SyncResponseRedirect returns a new syncResponse with a location, indicating
// a permanent redirect.
func SyncResponseRedirect(address string) Response {
	return &syncResponse{success: true, location: address, code: http.StatusPermanentRedirect}
}

// SyncResponseHeaders returns a new syncResponse with headers.
func SyncResponseHeaders(success bool, metadata any, headers map[string]string) Response {
	return &syncResponse{success: success, metadata: metadata, headers: headers}
}

// SyncResponsePlain return a new syncResponse with plaintext.
func SyncResponsePlain(success bool, compress bool, metadata string) Response {
	return &syncResponse{success: success, metadata: metadata, plaintext: true, compress: compress}
}

// Render writes the response to the provided http.ResponseWriter.
func (r *syncResponse) Render(w http.ResponseWriter) error {
	// Set an appropriate ETag header
	if r.etag != nil {
		etag, err := localUtil.EtagHash(r.etag)
		if err == nil {
			w.Header().Set("ETag", fmt.Sprintf("\"%s\"", etag))
		}
	}

	if r.headers != nil {
		for h, v := range r.headers {
			w.Header().Set(h, v)
		}
	}

	if r.location != "" {
		w.Header().Set("Location", r.location)
		if r.code == 0 {
			r.code = 201
		}
	}

	// Handle plain text headers.
	if r.plaintext {
		w.Header().Set("Content-Type", "text/plain")
	}

	// Handle compression.
	if r.compress {
		w.Header().Set("Content-Encoding", "gzip")
	}

	// Write header and status code.
	if r.code == 0 {
		r.code = http.StatusOK
	}

	if w.Header().Get("Connection") != "keep-alive" {
		w.WriteHeader(r.code)
	}

	// Prepare the JSON response
	status := api.Success
	if !r.success {
		status = api.Failure

		// If the metadata is an error, consider the response a SmartError
		// to propagate the data and preserve the status code.
		err, ok := r.metadata.(error)
		if ok {
			return SmartError(err).Render(w)
		}
	}

	// Handle plain text responses.
	if r.plaintext {
		if r.metadata != nil {
			if r.compress {
				comp := gzip.NewWriter(w)
				defer logger.WarnOnError(comp.Close, "Failed to close gzip writer")

				_, err := comp.Write([]byte(r.metadata.(string)))
				if err != nil {
					return err
				}
			} else {
				_, err := w.Write([]byte(r.metadata.(string)))
				if err != nil {
					return err
				}
			}
		}

		return nil
	}

	// Handle JSON responses.
	resp := api.ResponseRaw{
		Type:       api.SyncResponse,
		Status:     status.String(),
		StatusCode: int(status),
		Metadata:   r.metadata,
	}

	var debugLogger logger.Logger
	if debug {
		debugLogger = logger.AddContext(logger.Ctx{"http_code": r.code})
	}

	return localUtil.WriteJSON(w, resp, debugLogger)
}

func (r *syncResponse) String() string {
	if r.success {
		return "success"
	}

	return "failure"
}

// Code returns the HTTP code.
func (r *syncResponse) Code() int {
	return r.code
}

// Error response.
type errorResponse struct {
	code int    // Code to return in both the HTTP header and Code field of the response body.
	msg  string // Message to return in the Error field of the response body.
}

// ErrorResponse returns an error response with the given code and msg.
func ErrorResponse(code int, msg string) Response {
	return &errorResponse{code, msg}
}

// BadRequest returns a bad request response (400) with the given error.
func BadRequest(err error) Response {
	return &errorResponse{http.StatusBadRequest, err.Error()}
}

// Conflict returns a conflict response (409) with the given error.
func Conflict(err error) Response {
	message := "already exists"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusConflict, message}
}

// Forbidden returns a forbidden response (403) with the given error.
func Forbidden(err error) Response {
	message := "not authorized"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusForbidden, message}
}

// InternalError returns an internal error response (500) with the given error.
func InternalError(err error) Response {
	return &errorResponse{http.StatusInternalServerError, err.Error()}
}

// NotFound returns a not found response (404) with the given error.
func NotFound(err error) Response {
	message := "not found"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusNotFound, message}
}

// NotImplemented returns a not implemented response (501) with the given error.
func NotImplemented(err error) Response {
	message := "not implemented"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusNotImplemented, message}
}

// PreconditionFailed returns a precondition failed response (412) with the
// given error.
func PreconditionFailed(err error) Response {
	return &errorResponse{http.StatusPreconditionFailed, err.Error()}
}

// Unavailable return an unavailable response (503) with the given error.
func Unavailable(err error) Response {
	message := "unavailable"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusServiceUnavailable, message}
}

func (r *errorResponse) String() string {
	return r.msg
}

// Code returns the HTTP code.
func (r *errorResponse) Code() int {
	return r.code
}

// Render writes the response to the provided http.ResponseWriter.
func (r *errorResponse) Render(w http.ResponseWriter) error {
	var output io.Writer

	buf := &bytes.Buffer{}
	output = buf
	var captured *bytes.Buffer
	if debug {
		captured = &bytes.Buffer{}
		output = io.MultiWriter(buf, captured)
	}

	resp := api.ResponseRaw{
		Type:  api.ErrorResponse,
		Error: r.msg,
		Code:  r.code, // Set the error code in the Code field of the response body.
	}

	err := json.NewEncoder(output).Encode(resp)
	if err != nil {
		return err
	}

	if debug {
		debugLogger := logger.AddContext(logger.Ctx{"http_code": r.code})
		localUtil.DebugJSON("Error Response", captured, debugLogger)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if w.Header().Get("Connection") != "keep-alive" {
		w.WriteHeader(r.code) // Set the error code in the HTTP header response.
	}

	_, err = fmt.Fprint(w, buf.String())

	return err
}

// FileResponseEntry represents a file response entry.
type FileResponseEntry struct {
	// Required.
	Identifier string
	Filename   string

	// Read from a filesystem path.
	Path string

	// Read from a file.
	File         io.ReadSeeker
	FileSize     int64
	FileModified time.Time

	// Optional.
	Cleanup func()

	// Optional, how long the client gets to retrieve the file (single file responses only).
	Timeout time.Duration
}

type fileResponse struct {
	req     *http.Request
	files   []FileResponseEntry
	headers map[string]string
}

// FileResponse returns a new file response.
func FileResponse(r *http.Request, files []FileResponseEntry, headers map[string]string) Response {
	return &fileResponse{r, files, headers}
}

// Render writes the response to the provided http.ResponseWriter.
func (r *fileResponse) Render(w http.ResponseWriter) error {
	if r.headers != nil {
		for k, v := range r.headers {
			w.Header().Set(k, v)
		}
	}

	// No file, well, it's easy then
	if len(r.files) == 0 {
		return nil
	}

	// For a single file, return it inline
	if len(r.files) == 1 {
		var rs io.ReadSeeker
		var mt time.Time
		var sz int64

		if r.files[0].Cleanup != nil {
			defer r.files[0].Cleanup()
		}

		// Don't let a stalled client hold on to the file.
		if r.files[0].Timeout > 0 {
			err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(r.files[0].Timeout))
			if err != nil {
				return err
			}
		}

		if r.files[0].File != nil {
			rs = r.files[0].File
			mt = r.files[0].FileModified
			sz = r.files[0].FileSize
		} else {
			f, err := os.Open(r.files[0].Path)
			if err != nil {
				return err
			}

			defer logger.WarnOnError(f.Close, "Failed to close file")

			fi, err := f.Stat()
			if err != nil {
				return err
			}

			mt = fi.ModTime()
			sz = fi.Size()
			rs = f
		}

		// Only set Content-Type header if it is still set to the default or not yet set at all.
		if w.Header().Get("Content-Type") == "application/json" || w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/octet-stream")
		}

		w.Header().Set("Content-Length", fmt.Sprintf("%d", sz))
		w.Header().Set("Content-Disposition", fmt.Sprintf("inline;filename=%s", r.files[0].Filename))

		http.ServeContent(w, r.req, r.files[0].Filename, mt, rs)

		return nil
	}

	// Now the complex multipart answer.
	mw := multipart.NewWriter(w)
	defer logger.WarnOnError(mw.Close, "Failed to close multipart writer")

	w.Header().Set("Content-Type", mw.FormDataContentType())
	w.Header().Set("Transfer-Encoding", "chunked")

	for _, entry := range r.files {
		err := func() error {
			var rd io.Reader
			if entry.File != nil {
				rd = entry.File
			} else {
				fd, err := os.Open(entry.Path)
				if err != nil {
					return err
				}

				defer logger.WarnOnError(fd.Close, "Failed to close file")

				rd = fd
			}

			fw, err := mw.CreateFormFile(entry.Identifier, entry.Filename)
			if err != nil {
				return err
			}

			_, err = util.SafeCopy(fw, rd)
			if err != nil {
				return err
			}

			if entry.Cleanup != nil {
				entry.Cleanup()
			}

			return nil
		}()
		if err != nil {
			return err
		}
	}

	return mw.Close()
}

func (r *fileResponse) String() string {
	return fmt.Sprintf("%d files", len(r.files))
}

// Code returns the HTTP code.
func (r *fileResponse) Code() int {
	return http.StatusOK
}

type forwardedResponse struct {
	client  incus.InstanceServer
	request *http.Request
}

// ForwardedResponse takes a request directed to a node and forwards it to
// another node, writing back the response it gegs.
func ForwardedResponse(client incus.InstanceServer, req *http.Request) Response {
	return &forwardedResponse{
		client:  client,
		request: req,
	}
}

// Render writes the response to the provided http.ResponseWriter.
func (r *forwardedResponse) Render(w http.ResponseWriter) error {
	info, err := r.client.GetConnectionInfo()
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s%s", info.Addresses[0], r.request.URL.RequestURI())
	forwarded, err := http.NewRequestWithContext(r.request.Context(), r.request.Method, url, r.request.Body)
	if err != nil {
		return err
	}

	// Keep the query as received, NewRequest cuts it at a raw "#" which the server accepts as part of it.
	forwarded.URL.RawQuery = r.request.URL.RawQuery

	for key := range r.request.Header {
		forwarded.Header.Set(key, r.request.Header.Get(key))
	}

	// The cluster user agents are only for the requests of the members themselves.
	if r.request.Context().Value(request.CtxProtocol) != "cluster" && clusterRequest.UserAgentClientType(forwarded.Header.Get("User-Agent")) != clusterRequest.ClientTypeNormal {
		forwarded.Header.Del("User-Agent")
	}

	forwarded.Header.Set("X-Incus-forwarded-host", r.request.Host)

	httpClient, err := r.client.GetHTTPClient()
	if err != nil {
		return err
	}

	response, err := httpClient.Do(forwarded)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(response.Body.Close, "Failed to close response body")

	for key := range response.Header {
		w.Header().Set(key, response.Header.Get(key))
	}

	// Send the headers with no wait, long operations send body after completion this avoids ResponseHeaderTimeout errors on clients.
	w.WriteHeader(response.StatusCode)
	f, ok := w.(http.Flusher)
	if ok {
		f.Flush()
	}

	_, err = util.SafeCopy(w, response.Body)
	return err
}

func (r *forwardedResponse) String() string {
	return fmt.Sprintf("request to %s", r.request.URL)
}

// Code returns the HTTP code.
func (r *forwardedResponse) Code() int {
	return http.StatusOK
}

type manualResponse struct {
	hook func(w http.ResponseWriter) error
}

// ManualResponse creates a new manual response responder.
func ManualResponse(hook func(w http.ResponseWriter) error) Response {
	return &manualResponse{hook: hook}
}

// Render writes the response to the provided http.ResponseWriter.
func (r *manualResponse) Render(w http.ResponseWriter) error {
	return r.hook(w)
}

func (r *manualResponse) String() string {
	return "unknown"
}

// Code returns the HTTP code.
func (r *manualResponse) Code() int {
	return http.StatusNotImplemented
}

// Unauthorized return an unauthorized response (401) with the given error.
func Unauthorized(err error) Response {
	message := "unauthorized"
	if err != nil {
		message = err.Error()
	}

	return &errorResponse{http.StatusUnauthorized, message}
}

// UpgradeResponse upgrades the connection and connects to the backend server.
func UpgradeResponse(r *http.Request, conn net.Conn, protocol string, cleanup func()) Response {
	return &upgradeResponse{req: r, conn: conn, protocol: protocol, cleanup: cleanup}
}

type upgradeResponse struct {
	req      *http.Request
	conn     net.Conn
	protocol string
	cleanup  func()
}

var (
	upgradedConnsMu sync.Mutex
	upgradedConns   = map[*upgradeResponse]net.Conn{}
)

// CloseUpgradedConnections closes the hijacked connections whose request matches.
func CloseUpgradedConnections(match func(r *http.Request) bool) {
	upgradedConnsMu.Lock()
	defer upgradedConnsMu.Unlock()

	for resp, conn := range upgradedConns {
		if match(resp.req) {
			_ = conn.Close()
		}
	}
}

// String returns the response type name.
func (r *upgradeResponse) String() string {
	return r.protocol + " handler"
}

// Code returns the HTTP code.
func (r *upgradeResponse) Code() int {
	return http.StatusOK
}

// Render handles the HTTP connection.
func (r *upgradeResponse) Render(w http.ResponseWriter) error {
	if r.cleanup != nil {
		defer r.cleanup()
	}

	defer logger.WarnOnErrorExcept(r.conn.Close, []error{net.ErrClosed}, "Failed to close connection")

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return api.StatusErrorf(http.StatusInternalServerError, "Webserver doesn't support hijacking")
	}

	remoteConn, _, err := hijacker.Hijack()
	if err != nil {
		return api.StatusErrorf(http.StatusInternalServerError, "Failed to hijack connection: %v", err)
	}

	defer logger.WarnOnErrorExcept(remoteConn.Close, []error{net.ErrClosed}, "Failed to close remote connection")

	// Keep track of it so a lost trust can end it.
	upgradedConnsMu.Lock()
	upgradedConns[r] = remoteConn
	upgradedConnsMu.Unlock()

	defer func() {
		upgradedConnsMu.Lock()
		delete(upgradedConns, r)
		upgradedConnsMu.Unlock()
	}()

	remoteTCP, _ := tcp.ExtractConn(remoteConn)
	if remoteTCP != nil {
		// Apply TCP timeouts if remote connection is TCP (rather than Unix).
		err = tcp.SetTimeouts(remoteTCP, 0)
		if err != nil {
			return api.StatusErrorf(http.StatusInternalServerError, "Failed setting TCP timeouts on remote connection: %v", err)
		}
	}

	err = Upgrade(remoteConn, r.protocol)
	if err != nil {
		return api.StatusErrorf(http.StatusInternalServerError, "%s", err.Error())
	}

	if r.protocol == "nbd" {
		// A bit of a hack to handle the fact that NBD is a protocol where
		// the server speaks first, immediately sending a connection header when
		// processing a new connection. This immediate bit of raw data can hit the
		// client prior to it having completed the HTTP part of the upgrade,
		// causing that header message to get dropped.
		time.Sleep(250 * time.Millisecond)
	}

	ctx, cancel := context.WithCancel(r.req.Context())
	l := logger.AddContext(logger.Ctx{
		"local":  remoteConn.LocalAddr(),
		"remote": remoteConn.RemoteAddr(),
	})

	wg := sync.WaitGroup{}
	wg.Go(func() {
		_, err := util.SafeCopy(remoteConn, r.conn)
		if err != nil {
			if ctx.Err() == nil {
				l.Warn("Failed copying data from local to remote connection", logger.Ctx{"err": err})
			}
		}

		cancel()               // Cancel context first so when remoteConn is closed it doesn't cause a warning.
		_ = remoteConn.Close() // Trigger the cancellation of the util.SafeCopy reading from remoteConn.
	})

	_, err = util.SafeCopy(r.conn, remoteConn)
	if err != nil {
		if ctx.Err() == nil {
			l.Warn("Failed copying data from remote to local connection", logger.Ctx{"err": err})
		}
	}

	cancel() // Cancel context first so when conn is closed it doesn't cause a warning.

	err = r.conn.Close() // Trigger the cancellation of the util.SafeCopy reading from conn.
	if err != nil {
		return fmt.Errorf("Failed closing connection to remote server: %w", err)
	}

	wg.Wait() // Wait for copy go routine to finish.

	return nil
}

type pipeResponse struct {
	req     *http.Request
	reader  *io.PipeReader
	timeout time.Duration
	cancel  func()
}

// PipeResponse returns a new pipe response.
// A client accepting no data for the timeout gets dropped, cancel is called when the response is cut short.
func PipeResponse(r *http.Request, reader *io.PipeReader, timeout time.Duration, cancel func()) Response {
	return &pipeResponse{r, reader, timeout, cancel}
}

// Code returns the HTTP code.
func (r *pipeResponse) Code() int {
	return http.StatusOK
}

// stallWriter fails a write which the client doesn't accept within the timeout.
type stallWriter struct {
	w       io.Writer
	rc      *http.ResponseController
	timeout time.Duration
}

// Write sends and flushes the data under a deadline of its own.
func (s *stallWriter) Write(p []byte) (int, error) {
	err := s.rc.SetWriteDeadline(time.Now().Add(s.timeout))
	if err != nil {
		return 0, err
	}

	n, err := s.w.Write(p)
	if err == nil {
		err = s.rc.Flush()
	}

	// An HTTP/2 deadline resets the stream even with no write pending, so clear it.
	_ = s.rc.SetWriteDeadline(time.Time{})

	return n, err
}

// Render writes the response.
func (r *pipeResponse) Render(w http.ResponseWriter) error {
	defer logger.WarnOnError(r.reader.Close, "Failed to close reader")

	rc := http.NewResponseController(w)

	var dst io.Writer = w
	if r.timeout > 0 {
		dst = &stallWriter{w: w, rc: rc, timeout: r.timeout}
	}

	// Stop waiting for data once the client is gone.
	stop := context.AfterFunc(r.req.Context(), func() { _ = r.reader.CloseWithError(r.req.Context().Err()) })
	defer stop()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(r.Code())

	// We really want to flush the headers now, so that we do not hit a timeout on the receiver side
	// in the case of slow optimized storage export.
	_ = rc.Flush()

	_, err := util.SafeCopy(dst, r.reader)
	if err != nil {
		if r.cancel != nil {
			r.cancel()
		}

		// It's too late to send a clean error back to the client, so
		// instead use the Go HTTP ErrAbortHandler logic to terminate the
		// connection. This does not cause the daemon itself to panic.
		panic(http.ErrAbortHandler)
	}

	// Bound the end of the response as well, the server clears this once done.
	if r.timeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(r.timeout))
	}

	return nil
}

// String returns a quick description of the response.
func (r *pipeResponse) String() string {
	return "pipe handler"
}
