package gcs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/ripta/ssp/proxy"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/hlog"
)

type handler struct {
	Client  *storage.Client
	Bucket  string
	KeyFile string

	proxy.Options
}

func NewHandler(bucket, keyFile string, opts proxy.Options) (http.Handler, error) {
	c, err := newClient(context.Background(), keyFile)
	if err != nil {
		return nil, err
	}

	h := handler{
		Client:  c,
		Bucket:  bucket,
		KeyFile: keyFile,
		Options: opts,
	}
	return &h, nil
}

func newClient(ctx context.Context, keyFile string) (*storage.Client, error) {
	if keyFile == "" {
		return storage.NewClient(ctx)
	}

	// gcs_key_file has always accepted every credential type the client library understands. The
	// typed replacement would declare a single type, which a later library release could enforce and
	// so reject key files that load today.
	return storage.NewClient(ctx, option.WithCredentialsFile(keyFile)) //nolint:staticcheck // see above
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")

	log := hlog.FromRequest(r)
	log.UpdateContext(func(c zerolog.Context) zerolog.Context {
		return c.
			Str("gcs_bucket", h.Bucket).
			Str("gcs_key", path)
	})

	if path == "" || strings.HasSuffix(path, "/") {
		var foundPath string
		for _, candidate := range h.IndexFiles {
			if h.hasObject(r, path+candidate) {
				foundPath = path + candidate
				break
			}
		}

		if foundPath == "" {
			if h.Autoindex != nil && *h.Autoindex {
				if path == "/" {
					h.serveDirectoryListing(w, r, "")
				} else {
					h.serveDirectoryListing(w, r, path)
				}
			} else {
				http.Error(w, "Could not find a valid index file. Additionally, directory listing was denied.", http.StatusForbidden)
			}
			return
		}
		path = foundPath
	}

	h.serveFile(w, r, path)
}

func (h *handler) getObject(r *http.Request, path string) (*storage.ObjectHandle, *storage.ObjectAttrs, error) {
	obj := h.Client.Bucket(h.Bucket).Object(path)
	attrs, err := obj.Attrs(r.Context())
	if err != nil {
		return nil, nil, err
	}
	return obj, attrs, nil
}

func (h *handler) hasObject(r *http.Request, path string) bool {
	_, err := h.Client.Bucket(h.Bucket).Object(path).Attrs(r.Context())
	return err == nil
}

func (h *handler) listObjects(r *http.Request, prefix string) *storage.ObjectIterator {
	q := storage.Query{
		Delimiter: "/",
		Prefix:    prefix,
	}
	return h.Client.Bucket(h.Bucket).Objects(r.Context(), &q)
}

func (h *handler) serveDirectoryListing(w http.ResponseWriter, r *http.Request, path string) {
	log := hlog.FromRequest(r)

	var files []proxy.DirectoryEntry
	it := h.listObjects(r, path)
	for {
		obj, err := it.Next()
		if err != nil {
			if err == iterator.Done {
				break
			}
			log.Error().Err(err).Msg("generic GCS listing error")
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		files = append(files, proxy.DirectoryEntry{
			Name:    strings.TrimPrefix(obj.Name, path),
			Size:    obj.Size,
			ModTime: &obj.Created,
		})
	}

	listing := proxy.DirectoryListing{
		Entries: files,
	}
	if err := proxy.RenderDirectoryListing(w, listing); err != nil {
		log.Error().Err(err).Msg("directory listing render error")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *handler) serveFile(w http.ResponseWriter, r *http.Request, path string) {
	log := hlog.FromRequest(r)

	// Request from GCS
	obj, attrs, err := h.getObject(r, path)
	if err != nil {
		log.Error().Err(err).Msg("")
		status := errorStatus(err)
		http.Error(w, http.StatusText(status), status)
		return
	}

	if attrs.Prefix != "" {
		dirpath := r.RequestURI + "/"
		w.Header().Add("Location", dirpath)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}

	// An empty object has nothing to read, so it skips the reader.
	if attrs.Size == 0 {
		copyObjectHeaders(w, attrs)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Open the reader before setting any object headers. http.Error keeps headers already set, so a
	// failed read would send them along with the error. A Content-Encoding of gzip on a plain-text
	// error body breaks the client outright.
	body, err := obj.NewReader(r.Context())
	if err != nil {
		log.Error().Err(err).Msg("")
		status := errorStatus(err)
		http.Error(w, http.StatusText(status), status)
		return
	}
	defer func() { _ = body.Close() }()

	copyObjectHeaders(w, attrs)
	copyStringHeader(w, "Content-Length", strconv.FormatInt(attrs.Size, 10))

	if n, err := io.Copy(w, body); err != nil {
		log.Error().Err(err).Int64("bytes_written", n).Msg("")
		return
	}
}

// copyObjectHeaders copies the object's passthrough headers from GCS to the response.
func copyObjectHeaders(w http.ResponseWriter, attrs *storage.ObjectAttrs) {
	copyStringHeader(w, "Cache-Control", attrs.CacheControl)
	copyStringHeader(w, "Content-Disposition", attrs.ContentDisposition)
	copyStringHeader(w, "Content-Encoding", attrs.ContentEncoding)
	copyStringHeader(w, "Content-Language", attrs.ContentLanguage)
	copyStringHeader(w, "Content-Type", attrs.ContentType)

	// Copy the Last-Modified header as long as it's not the zero value
	if t := attrs.Created; !t.Equal(time.Time{}) {
		s := t.UTC().Format(http.TimeFormat)
		copyStringHeader(w, "Last-Modified", s)
	}
}

// errorStatus picks the response status for a failed GCS call. A missing object is a 404. Any other
// error GCS answered keeps GCS's status. An error with no usable GCS status, such as a transport
// failure, is a 503.
//
// Callers send only the status text as the body. GCS error messages name the bucket, the service
// account, and its project, so they go to the log and never to the client.
func errorStatus(err error) int {
	if errors.Is(err, storage.ErrObjectNotExist) {
		return http.StatusNotFound
	}

	// A googleapi.Error can carry any non-2xx code, but only an error status makes sense to send on.
	// http.Error panics on a code outside 100-999.
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok && apiErr.Code >= 400 && apiErr.Code <= 599 {
		return apiErr.Code
	}

	return http.StatusServiceUnavailable
}

func copyStringHeader(w http.ResponseWriter, k, v string) {
	if v != "" {
		w.Header().Add(k, v)
	}
}
