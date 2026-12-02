package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vocdoni/saas-backend/account"
	"github.com/vocdoni/saas-backend/api/apicommon"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/errors"
	"github.com/vocdoni/saas-backend/internal"
	"github.com/vocdoni/saas-backend/objectstorage"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/log"
)

const (
	// mediaFetchTimeout bounds the whole fetch of one external image, redirects included.
	mediaFetchTimeout = 10 * time.Second
	// mediaMaxBytes caps the size of an imported image: what the object storage accepts, so no
	// fetch downloads more than could be stored.
	mediaMaxBytes = objectstorage.MaxObjectSize
	// mediaMaxTotalBytes caps the bytes all the imports of one request download together.
	mediaMaxTotalBytes = 64 * internal.MiB
	// mediaMaxImports caps the distinct external image URLs one request imports. A process with
	// the most questions and a header plus a default and thumbnail image per choice fits well under it.
	mediaMaxImports = 64
	// mediaMaxRedirects caps how many redirects an external image fetch follows.
	mediaMaxRedirects = 3
	// mediaImportWorkers bounds how many images one request imports at once.
	mediaImportWorkers = 4
)

// Reasons an image could not be imported or hashed, the only detail of the failure a client sees:
// the underlying error may name resolved addresses or internals, so it is only logged.
const (
	mediaReasonUnreachable = "not reachable"
	mediaReasonNotAllowed  = "not allowed"
	mediaReasonNotImage    = "not an image"
	mediaReasonTooLarge    = "too large"
	mediaReasonInvalidURL  = "invalid url"
	mediaReasonNotStored   = "not stored by this backend; save the process again to import it"
	mediaReasonUnreadable  = "stored object not readable"
	mediaReasonFailed      = "could not be imported"
)

// errMediaAddressNotAllowed is the dial-time refusal of an address mediaIPAllowed rejects.
var errMediaAddressNotAllowed = fmt.Errorf("address not allowed")

// mediaError is a failed image import or hash: reason is safe to show the client, err is the
// underlying cause, for the server log only.
type mediaError struct {
	reason string
	err    error
}

func (e *mediaError) Error() string {
	if e.err == nil {
		return e.reason
	}
	return e.reason + ": " + e.err.Error()
}

func (e *mediaError) Unwrap() error { return e.err }

// mediaErrorReason returns the client-safe reason of err.
func mediaErrorReason(err error) string {
	if me, ok := stderrors.AsType[*mediaError](err); ok {
		return me.reason
	}
	return mediaReasonFailed
}

// mediaIPAllowed is checked when dialing, so no redirect or DNS answer reaches an address it
// refuses; tests swap it to reach their loopback image server. A literal, not isPublicIP itself:
// swag panics on a var naming a func declared in another file.
var mediaIPAllowed = func(addr netip.Addr) bool { return isPublicIP(addr) }

// newMediaHTTPClient returns the HTTP client external images are fetched with: no proxy, every
// dialed address checked against allowed, at most mediaMaxRedirects redirects and only to http(s).
func newMediaHTTPClient(allowed func(netip.Addr) bool) *http.Client {
	dialer := &net.Dialer{
		Timeout: mediaFetchTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("invalid address %q: %w", address, err)
			}
			if !allowed(addrPort.Addr()) {
				return fmt.Errorf("%w: %s", errMediaAddressNotAllowed, addrPort.Addr())
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: mediaFetchTimeout,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   mediaFetchTimeout,
			ResponseHeaderTimeout: mediaFetchTimeout,
			DisableKeepAlives:     true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > mediaMaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
}

// fetchImage downloads an external image: an http(s) URL answering 200 with at most limit bytes
// of body. Whether the body is an image is decided by the object storage on import. Errors are
// *mediaError.
func fetchImage(client *http.Client, rawURL string, limit int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &mediaError{reason: mediaReasonInvalidURL, err: err}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, &mediaError{reason: mediaReasonInvalidURL, err: fmt.Errorf("unsupported scheme %q", u.Scheme)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), mediaFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), http.NoBody)
	if err != nil {
		return nil, &mediaError{reason: mediaReasonInvalidURL, err: err}
	}
	resp, err := client.Do(req)
	if err != nil {
		if stderrors.Is(err, errMediaAddressNotAllowed) {
			return nil, &mediaError{reason: mediaReasonNotAllowed, err: err}
		}
		return nil, &mediaError{reason: mediaReasonUnreachable, err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, &mediaError{reason: mediaReasonUnreachable, err: fmt.Errorf("status %d", resp.StatusCode)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &mediaError{reason: mediaReasonUnreachable, err: fmt.Errorf("reading body: %w", err)}
	}
	if int64(len(data)) > limit {
		return nil, &mediaError{reason: mediaReasonTooLarge, err: fmt.Errorf("over %d bytes", limit)}
	}
	return data, nil
}

// imageRef is one image URL a process carries, named by the request field it came from, with the
// setter that repoints that field at another URL.
type imageRef struct {
	field string
	url   string
	set   func(string)
}

// processImageRefs returns every image URL a process request carries: its header and each
// question's choice images (metadata.choices[].image, a URL or a {default, thumbnail} object).
func processImageRefs(header *string, questions []apicommon.VotingProcessQuestionRequest) []imageRef {
	var refs []imageRef
	if *header != "" {
		refs = append(refs, imageRef{field: "header", url: *header, set: func(u string) { *header = u }})
	}
	for i := range questions {
		prefix := fmt.Sprintf("questions[%d]", i)
		refs = append(refs, questionImageRefs(prefix, questions[i].Metadata, questions[i].Choices)...)
	}
	return refs
}

// questionImageRefs returns the choice image URLs of one question's metadata, prefixing each
// field name with prefix. A choice image is named after the choice it belongs to, matched by value;
// an entry matching no choice is never published, so its images are not imported.
func questionImageRefs(prefix string, metadata map[string]any, choices []db.Choice) []imageRef {
	var refs []imageRef
	for _, entry := range account.ChoicesMetaEntries(metadata) {
		value, ok := account.ChoiceMetaValue(entry)
		if !ok {
			continue
		}
		for k := range choices {
			if choices[k].Value == value {
				refs = append(refs, choiceImageRefs(fmt.Sprintf("%s.choices[%d].image", prefix, k), entry)...)
				break
			}
		}
	}
	return refs
}

// choiceImageRefs returns the image URLs of one choice's display info entry: its "image" as a
// plain URL, or the "default" and "thumbnail" URLs of an image object.
func choiceImageRefs(field string, entry map[string]any) []imageRef {
	if image, ok := entry["image"].(string); ok {
		if image == "" {
			return nil
		}
		return []imageRef{{field: field, url: image, set: func(u string) { entry["image"] = u }}}
	}
	image, ok := account.AsMap(entry["image"])
	if !ok {
		return nil
	}
	var refs []imageRef
	for _, key := range []string{"default", "thumbnail"} {
		if u, ok := image[key].(string); ok && u != "" {
			refs = append(refs, imageRef{field: field + "." + key, url: u, set: func(u string) { image[key] = u }})
		}
	}
	return refs
}

// importImages copies every external image among refs into this backend's object storage and
// repoints its field at the local copy, so what is stored, published and hashed never depends on
// a remote server again. Images already served by the object storage are left as they are. The
// fetches run concurrently (at most mediaImportWorkers at once) and the fields are repointed only
// once all of them succeeded: on a failure nothing is changed and the error, an
// ErrMediaUnavailable, names the field, the URL and a reason. The same URL is fetched once.
// Copies stored before a failure stay: objects are content-addressed and may be shared.
func (a *API) importImages(refs []imageRef, owner string) error {
	local := make(map[string]string)
	var external []string
	for _, ref := range refs {
		if _, ok := a.objectStorage.LocalName(ref.url); ok {
			continue
		}
		if _, seen := local[ref.url]; !seen {
			local[ref.url] = ""
			external = append(external, ref.url)
		}
	}
	if len(external) == 0 {
		return nil
	}
	if len(external) > mediaMaxImports {
		return errors.ErrMediaUnavailable.Withf("%d external images, at most %d can be imported at once",
			len(external), mediaMaxImports)
	}
	client := newMediaHTTPClient(mediaIPAllowed)
	budget := &atomic.Int64{}
	budget.Store(mediaMaxTotalBytes)
	errs := make([]error, len(external))
	imported := make([]string, len(external))
	sem := make(chan struct{}, mediaImportWorkers)
	var wg sync.WaitGroup
	for i, u := range external {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			imported[i], errs[i] = a.importImage(client, u, owner, budget)
		})
	}
	wg.Wait()
	for _, ref := range refs {
		for i, u := range external {
			if u == ref.url && errs[i] != nil {
				log.Warnw("could not import process image", "field", ref.field, "url", u, "error", errs[i])
				return errors.ErrMediaUnavailable.Withf("%s: %s: %s", ref.field, u, mediaErrorReason(errs[i]))
			}
		}
	}
	for i, u := range external {
		local[u] = imported[i]
	}
	for _, ref := range refs {
		if u, ok := local[ref.url]; ok {
			ref.set(u)
		}
	}
	return nil
}

// importImage fetches one external image and stores it in the object storage, which accepts only
// the image types it supports, returning the local URL of the copy. The fetch is charged to budget,
// the bytes the request may still download; an exhausted budget is too large.
func (a *API) importImage(client *http.Client, u, owner string, budget *atomic.Int64) (string, error) {
	remaining := budget.Load()
	if remaining <= 0 {
		return "", &mediaError{reason: mediaReasonTooLarge, err: fmt.Errorf("request over %d bytes", mediaMaxTotalBytes)}
	}
	data, err := fetchImage(client, u, min(mediaMaxBytes, remaining))
	if err != nil {
		return "", err
	}
	if budget.Add(-int64(len(data))) < 0 {
		return "", &mediaError{reason: mediaReasonTooLarge, err: fmt.Errorf("request over %d bytes", mediaMaxTotalBytes)}
	}
	name, err := a.objectStorage.Put(bytes.NewReader(data), int64(len(data)), owner)
	switch {
	case err == nil:
		return a.objectStorage.LocalURL(name), nil
	case stderrors.Is(err, objectstorage.ErrorObjectTooLarge):
		return "", &mediaError{reason: mediaReasonTooLarge, err: err}
	case stderrors.Is(err, objectstorage.ErrorFileTypeNotSupported), stderrors.Is(err, objectstorage.ErrorObjectEmpty):
		return "", &mediaError{reason: mediaReasonNotImage, err: err}
	default:
		return "", fmt.Errorf("could not store image: %w", err)
	}
}

// imageHasher hashes the images of election metadata documents by content, from the bytes this
// backend's object storage holds (external images are imported when a process is saved, so
// building a document never touches the network). Each url is read once however many documents or
// choices name it.
type imageHasher struct {
	a     *API
	cache map[string]string
}

// newImageHasher returns an imageHasher with an empty cache.
func (a *API) newImageHasher() *imageHasher {
	return &imageHasher{a: a, cache: make(map[string]string)}
}

// hashes returns the lowercase hex SHA-256 of the content of each image url, keyed by url exactly
// as given; empty urls are skipped and nil is returned when there is none. Videos are never passed
// here (only their URL is committed). A url that is not a readable stored object is an
// ErrMediaUnavailable naming it.
func (h *imageHasher) hashes(urls ...string) (map[string]string, error) {
	var hashes map[string]string
	for _, u := range urls {
		if u == "" {
			continue
		}
		sum, err := h.hash(u)
		if err != nil {
			log.Warnw("could not hash process image", "url", u, "error", err)
			return nil, errors.ErrMediaUnavailable.Withf("image %s: %s", u, mediaErrorReason(err))
		}
		if hashes == nil {
			hashes = make(map[string]string)
		}
		hashes[u] = sum
	}
	return hashes, nil
}

// hash returns the hex SHA-256 of the stored content of one image url, reading it once.
func (h *imageHasher) hash(u string) (string, error) {
	if sum, ok := h.cache[u]; ok {
		return sum, nil
	}
	name, ok := h.a.objectStorage.LocalName(u)
	if !ok {
		return "", &mediaError{reason: mediaReasonNotStored}
	}
	object, err := h.a.objectStorage.GetByName(name)
	if err != nil {
		return "", &mediaError{reason: mediaReasonUnreadable, err: err}
	}
	sum := sha256.Sum256(object.Data)
	h.cache[u] = hex.EncodeToString(sum[:])
	return h.cache[u], nil
}

// questionImageURLs returns the image urls of a question's choices (see account.ChoiceImageURLs),
// in choice order.
func questionImageURLs(q *db.VotingProcessQuestion) []string {
	_, choicesMeta := account.QuestionDisplayMeta(q.Metadata)
	var urls []string
	for _, ch := range q.Choices {
		urls = append(urls, account.ChoiceImageURLs(choicesMeta[ch.Value])...)
	}
	return urls
}

// publishMediaHashes hashes the images the election documents of a publish commit: the header for
// the parent election (unless it is already on chain) and each not yet published question's
// choice images, keyed by question id. A question without images has no entry. A process that does
// not commit its metadata hash commits no image hashes either: nothing would pin them.
func (a *API) publishMediaHashes(
	vp *db.VotingProcess, questions []db.VotingProcessQuestion,
) (parent map[string]string, byQuestion map[bson.ObjectID]map[string]string, err error) {
	if !vp.CommitMetadataHash {
		return nil, nil, nil
	}
	h := a.newImageHasher()
	if len(vp.UpstreamID) == 0 {
		if parent, err = h.hashes(vp.Header); err != nil {
			return nil, nil, err
		}
	}
	for i := range questions {
		if len(questions[i].UpstreamID) > 0 {
			continue
		}
		hashes, err := h.hashes(questionImageURLs(&questions[i])...)
		if err != nil {
			return nil, nil, err
		}
		if hashes != nil {
			if byQuestion == nil {
				byQuestion = make(map[bson.ObjectID]map[string]string)
			}
			byQuestion[questions[i].ID] = hashes
		}
	}
	return parent, byQuestion, nil
}
