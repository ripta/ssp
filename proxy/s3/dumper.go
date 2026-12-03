package s3

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/davecgh/go-spew/spew"
	"github.com/gorilla/mux"
)

var DumpRequestHandler = http.HandlerFunc(dumpRequest)

func dumpRequest(w http.ResponseWriter, r *http.Request) {
	d := spew.NewDefaultConfig()

	var b strings.Builder
	fmt.Fprintf(&b, "URL: %q\n", r.URL.Path)
	fmt.Fprintf(&b, "Host: %q\n", r.Host)
	fmt.Fprintf(&b, "RequestURI: %q\n", r.RequestURI)
	fmt.Fprintf(&b, "User-Agent: %q\n", r.UserAgent())

	q := d.Sdump(r.URL.Query())
	fmt.Fprintf(&b, "Query: %s", q)

	params := mux.Vars(r)
	b.WriteString("Params: " + d.Sdump(params))
	b.WriteString(d.Sdump(r))

	// The write fails only when the client went away, and then nobody is left to tell.
	_, _ = io.WriteString(w, b.String())
}
