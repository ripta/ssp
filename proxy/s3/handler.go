package s3

import (
	"context"
	"errors"
	"io"
	"net/http"
	pathpkg "path"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/hlog"

	"github.com/ripta/ssp/proxy"
)

type handler struct {
	Client *s3.Client
	Region string
	Bucket string

	proxy.Options
}

// NewHandler creates a new HTTP handler under the default session configuration
func NewHandler(region, bucket string, opts proxy.Options) (http.Handler, error) {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, err
	}

	if region != "" {
		cfg.Region = region
	}
	if cfg.Region == "" {
		return nil, errors.New("AWS region missing: you may need to set the AWS_REGION environment variable, or refer to the documentation")
	}

	if bucket == "" {
		return nil, errors.New("bucket name is required")
	}

	return &handler{
		Client:  s3.NewFromConfig(cfg, withQuietChecksumSkips),
		Region:  region,
		Bucket:  bucket,
		Options: opts,
	}, nil
}

// withQuietChecksumSkips stops the client from logging every GetObject of an object stored without
// a checksum. The SDK still validates checksums when S3 sends one.
func withQuietChecksumSkips(o *s3.Options) {
	o.DisableLogOutputChecksumValidationSkipped = true
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")

	log := hlog.FromRequest(r)
	log.UpdateContext(func(c zerolog.Context) zerolog.Context {
		return c.
			Str("s3_region", h.Region).
			Str("s3_bucket", h.Bucket).
			Str("s3_key", path)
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

func (h *handler) serveDirectoryListing(w http.ResponseWriter, r *http.Request, path string) {
	log := hlog.FromRequest(r)

	// Request from S3
	obj, err := h.listObjects(r, path)
	if err != nil {
		log.Error().Err(err).Msg("generic s3 listing error")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	var files []proxy.DirectoryEntry
	for _, content := range obj.Contents {
		files = append(files, proxy.DirectoryEntry{
			Name:    strings.TrimPrefix(aws.ToString(content.Key), path),
			Size:    aws.ToInt64(content.Size),
			ModTime: content.LastModified,
		})
	}

	var prefixes []string
	for _, cp := range obj.CommonPrefixes {
		prefixes = append(prefixes, strings.TrimPrefix(aws.ToString(cp.Prefix), path))
	}

	listing := proxy.DirectoryListing{
		Entries:     files,
		Prefixes:    prefixes,
		IsTruncated: aws.ToBool(obj.IsTruncated),
	}
	if err = proxy.RenderDirectoryListing(w, listing); err != nil {
		log.Error().Err(err).Msg("directory listing render error")
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

func (h *handler) serveFile(w http.ResponseWriter, r *http.Request, path string) {
	log := hlog.FromRequest(r)

	// Request from S3
	obj, err := h.getObject(r, path)
	if err != nil {
		// The SDK wraps transport failures in a ResponseError too, around a placeholder response with
		// status 0. Only an error that S3 itself answered carries a status worth passing on.
		//
		// The client gets the status text alone. S3 error messages can name the bucket, the caller's
		// IAM role, and its account ID, so the message and request ID go only to the log.
		var respErr *awshttp.ResponseError
		if errors.As(err, &respErr) && respErr.HTTPStatusCode() != 0 {
			var code string
			if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
				code = apiErr.ErrorCode()
			}

			status := respErr.HTTPStatusCode()
			log.Error().Err(err).
				Int("amz_status_code", status).
				Str("amz_code", code).
				Str("amz_request_id", respErr.ServiceRequestID()).
				Msg("")
			http.Error(w, http.StatusText(status), status)
		} else {
			log.Error().Err(err).Msg("generic s3 download error")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
		return
	}
	defer func() { _ = obj.Body.Close() }()

	// Immediately handle website redirects
	if aws.ToString(obj.WebsiteRedirectLocation) != "" {
		copyStringHeader(w, "Location", obj.WebsiteRedirectLocation)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}

	if aws.ToString(obj.ContentType) == "application/x-directory" && !strings.HasSuffix(r.RequestURI, "/") {
		dirpath := r.RequestURI + "/"
		copyStringHeader(w, "Location", &dirpath)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}

	// Copy common headers from S3 to the response
	copyStringHeader(w, "Cache-Control", obj.CacheControl)
	copyStringHeader(w, "Content-Disposition", obj.ContentDisposition)
	copyStringHeader(w, "Content-Encoding", obj.ContentEncoding)
	copyStringHeader(w, "Content-Language", obj.ContentLanguage)
	copyStringHeader(w, "Content-Type", obj.ContentType)
	copyStringHeader(w, "ETag", obj.ETag)
	copyStringHeader(w, "Expires", obj.ExpiresString)

	// Copy the Last-Modified header as long as it's not the zero value
	if t := aws.ToTime(obj.LastModified); !t.Equal(time.Time{}) {
		s := t.UTC().Format(http.TimeFormat)
		copyStringHeader(w, "Last-Modified", &s)
	}

	// Copy meta headers
	copyStringHeader(w, "X-Amz-Version-ID", obj.VersionId)
	for k, v := range obj.Metadata {
		copyStringHeader(w, "X-Amz-Meta-"+k, &v)
	}

	// Return "204 No Content" only if a Content-Length header in fact exists AND it's zero
	if obj.ContentLength != nil {
		v := aws.ToInt64(obj.ContentLength)
		if v == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Add("Content-Length", strconv.FormatInt(v, 10))
	}

	// Prepare "206 Partial Content" if Content-Range was returned
	if aws.ToString(obj.ContentRange) != "" {
		copyStringHeader(w, "Content-Range", obj.ContentRange)
		w.WriteHeader(http.StatusPartialContent)
	}

	if n, err := io.Copy(w, obj.Body); err != nil {
		log.Error().Err(err).Int64("bytes_written", n).Msg("")
		return
	}
}

func (h *handler) hasObject(r *http.Request, path string) bool {
	i := &s3.HeadObjectInput{
		Bucket: aws.String(h.Bucket),
		Key:    aws.String(objectKey(path)),
	}
	_, err := h.Client.HeadObject(r.Context(), i)
	return err == nil
}

func (h *handler) getObject(r *http.Request, path string) (*s3.GetObjectOutput, error) {
	i := &s3.GetObjectInput{
		Bucket: aws.String(h.Bucket),
		Key:    aws.String(objectKey(path)),
	}
	return h.Client.GetObject(r.Context(), i)
}

// objectKey cleans a key the way the pre-GA aws-sdk-go-v2 cleaned every HeadObject and GetObject
// path: repeated slashes collapse, "." and ".." segments resolve, and a trailing slash stays. The GA
// SDK sends keys exactly as given. Configs that lean on the old cleaning, such as an s3_prefix
// ending in a slash, keep fetching the same objects.
//
// Listings send their prefix as a query parameter, which the old SDK never cleaned, so they don't
// go through here.
func objectKey(key string) string {
	p := "/" + key
	cleaned := pathpkg.Clean(p)
	if strings.HasSuffix(p, "/") && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	return strings.TrimPrefix(cleaned, "/")
}

func (h *handler) listObjects(r *http.Request, prefix string) (*s3.ListObjectsV2Output, error) {
	i := &s3.ListObjectsV2Input{
		Bucket:    aws.String(h.Bucket),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
	}
	return h.Client.ListObjectsV2(r.Context(), i)
}

func copyStringHeader(w http.ResponseWriter, k string, v *string) {
	if s := aws.ToString(v); s != "" {
		w.Header().Add(k, s)
	}
}
