package postgres

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/entire-vc/evc-mesh/internal/extensions/catalog"
)

// serveExactReceipt answers Spark's exact receipt
// (catalog.json?scope=scoped&slug=&version=) the way Spark does for a public
// release: the one entry of defaultBody (a default catalogue body) with only
// the selected release, signed with priv. A slug or version the catalogue does
// not list, or one withheld(version) reports, is Spark's 404. It returns false
// when r is not a receipt request, so the caller serves the default catalogue.
func serveExactReceipt(w http.ResponseWriter, r *http.Request, defaultBody []byte, priv ed25519.PrivateKey, withheld func(version string) bool) bool {
	q := r.URL.Query()
	if q.Get("scope") != catalog.ScopeScoped {
		return false
	}
	slug, version := q.Get("slug"), q.Get("version")
	var cat catalog.Catalog
	if json.Unmarshal(defaultBody, &cat) != nil || (withheld != nil && withheld(version)) {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	for _, e := range cat.Extensions {
		if e.ID != slug {
			continue
		}
		for _, rel := range append([]catalog.Release{e.Latest}, e.Releases...) {
			if rel.Version != version {
				continue
			}
			e.Latest, e.Releases = rel, []catalog.Release{rel}
			body, err := json.Marshal(catalog.Catalog{Schema: 1, GeneratedAt: cat.GeneratedAt, Extensions: []catalog.Entry{e},
				Blocklist: []catalog.Block{}, Selection: &catalog.Selection{Scope: catalog.ScopeScoped, Slug: slug, Version: version}})
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			w.Header().Set(catalog.SignatureHeader, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body)))
			w.Header().Set("ETag", catalog.ETagOf(body))
			_, _ = w.Write(body)
			return true
		}
	}
	w.WriteHeader(http.StatusNotFound)
	return true
}
