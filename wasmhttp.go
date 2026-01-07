//go:build js && wasm

// Package wasmhttp provides interop between the Request and Response objects
// in JavaScript with their counterparts in net/http. This is useful when
// building ServiceWorkers in Go which handle the fetch event.
package wasmhttp

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"syscall/js"

	"github.com/nlepage/go-js-promise"
)

var (
	response  = js.Global().Get("Response")
	userAgent = js.Global().Get("navigator").Get("userAgent").String()
)

type readableStream struct {
	value js.Value
	buf   []byte
	off   int
}

// NewReader makes a io.ReadCloser from a JavaScript ReadableStream.
func NewReader(r js.Value) io.ReadCloser {
	return &readableStream{value: r.Call("getReader")}
}

func (r *readableStream) Read(p []byte) (int, error) {
	if r.off < len(r.buf) {
		n := copy(p, r.buf[r.off:])
		r.off += n
		return n, nil
	}

	r.off = 0

	res, err := promise.Await(r.value.Call("read"))
	if err != nil {
		return 0, err
	}

	if res.Get("done").Bool() {
		return 0, io.EOF
	}

	value := res.Get("value")
	l := value.Get("length").Int()

	if cap(r.buf) < l {
		r.buf = make([]byte, l)
	}
	if len(r.buf) < cap(r.buf) {
		r.buf = r.buf[:cap(r.buf)]
	}

	n := js.CopyBytesToGo(r.buf, value)
	r.buf = r.buf[:n]
	n = copy(p, r.buf[r.off:])
	r.off += n
	return n, nil
}

func (r *readableStream) Close() error {
	_, err := promise.Await(r.value.Call("cancel"))
	return err
}

// HeaderFromJS converts a JavaScript Headers object to a http.Header.
func HeaderFromJS(value js.Value) http.Header {
	header := make(http.Header)
	it := value.Call("entries")
	for {
		e := it.Call("next")
		if e.Get("done").Bool() {
			break
		}
		kvPair := e.Get("value")
		header.Add(kvPair.Index(0).String(), kvPair.Index(1).String())
	}
	return header
}

// HeaderToJS converts a http.Header to a js.Value compatible with fetch headers.
func HeaderToJS(headers http.Header) js.Value {
	m := make(map[string]any, len(headers))
	for k, vs := range headers {
		m[k] = strings.Join(vs, ", ")
	}
	return js.ValueOf(m)
}

// RequestFromJS converts a JavaScript request object into a http.Request.
func RequestFromJS(value js.Value) (*http.Request, error) {
	method := value.Get("method").String()
	rawURL := value.Get("url").String()
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}

	var body io.ReadCloser
	if jsBody := value.Get("body"); jsBody.Type() == js.TypeObject {
		body = NewReader(jsBody)
	}

	header := HeaderFromJS(value.Get("headers"))
	if len(header.Values("Referer")) == 0 {
		header.Set("Referer", value.Get("referrer").String())
	}
	if len(header.Values("User-Agent")) == 0 {
		header.Set("User-Agent", userAgent)
	}

	return &http.Request{
		Method:     method,
		URL:        u,
		Host:       u.Host,
		Body:       body,
		Header:     header,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		RequestURI: rawURL,
	}, nil
}

type Response interface {
	http.ResponseWriter
	http.Flusher
	io.Closer
}

type bufferedResponse struct {
	bytes.Buffer
	code        int
	header      http.Header
	wroteHeader bool
	resolve     func(any)
}

// NewBufferedResponse returns a Reponse which implements a http.ResponseWriter,
// and a corresponding js.Value which is a Promise that resolves to a JavaScript
// Response.
func NewBufferedResponse() (Response, js.Value) {
	promise, resolve, _ := promise.New()
	return &bufferedResponse{
		header:  make(http.Header),
		resolve: resolve,
	}, promise
}

func (r *bufferedResponse) Header() http.Header {
	return r.header
}

func (r *bufferedResponse) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.code = code
	// TODO: snapshot headers
}

func (r *bufferedResponse) Flush() {
	r.WriteHeader(200)
}

func (r *bufferedResponse) Close() error {
	r.WriteHeader(200)
	_, hasType := r.header["Content-Type"]
	hasTE := r.header.Get("Transfer-Encoding") != ""
	if !hasType && !hasTE {
		b := r.Bytes()
		if len(b) > 512 {
			b = b[:512]
		}
		r.header.Set("Content-Type", http.DetectContentType(b))
	}
	r.resolve(response.New(r.String(), map[string]any{
		"status":  r.code,
		"headers": HeaderToJS(r.header),
	}))
	return nil
}

// writeError bypasses the normal flow and overwrites the response to render a
// plain text error string.
func (r *bufferedResponse) writeError(msg string) {
	r.wroteHeader = true
	r.code = 500
	r.header.Set("Content-Type", "text/plain; charset=utf-8")
	r.Reset()
	r.WriteString(msg)
}

// HandlerToFetch returns a fetch compatible function that serves HTTP requests
// using http.Handler.
func HandlerToFetch(handler http.Handler) func(js.Value, []js.Value) any {
	return func(this js.Value, args []js.Value) any {
		bRes, promise := NewBufferedResponse()
		res := bRes.(*bufferedResponse) // allow using internal writeError
		go func() {
			defer func() {
				if err := res.Close(); err != nil {
					panic(err)
				}
			}()
			defer func() {
				if r := recover(); r != nil {
					b := make([]byte, 2048)
					n := runtime.Stack(b, false)
					res.writeError(fmt.Sprintf("%+v\n%s", r, b[:n]))
				}
			}()

			req, err := RequestFromJS(args[0])
			if err != nil {
				res.writeError(fmt.Sprintf("%+v", err))
				return
			}
			handler.ServeHTTP(res, req)
		}()
		return promise
	}
}
