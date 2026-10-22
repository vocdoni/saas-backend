package db

import (
	"bytes"
	"encoding/json"
	"testing"

	qt "github.com/frankban/quicktest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestPublishedCensusOmitsEmptyRoot pins that a census whose elections carry their own roots
// serializes without a root, so a client's fallback (?? in JS) is not short-circuited by "".
func TestPublishedCensusOmitsEmptyRoot(t *testing.T) {
	c := qt.New(t)
	out, err := json.Marshal(&Census{Published: PublishedCensus{URI: "https://csp.example"}})
	c.Assert(err, qt.IsNil)
	var got struct {
		Published map[string]any `json:"published"`
	}
	c.Assert(json.Unmarshal(out, &got), qt.IsNil)
	_, hasRoot := got.Published["root"]
	c.Assert(hasRoot, qt.IsFalse)
	c.Assert(got.Published["uri"], qt.Equals, "https://csp.example")

	out, err = json.Marshal(&Census{Published: PublishedCensus{Root: []byte{0x02, 0xab}}})
	c.Assert(err, qt.IsNil)
	c.Assert(json.Unmarshal(out, &got), qt.IsNil)
	c.Assert(got.Published["root"], qt.Equals, "02ab")
}

func TestOrganizationDisplayNameAndLogoURL(t *testing.T) {
	t.Run("MetaShapes", func(t *testing.T) {
		c := qt.New(t)

		// legacy plain-string storage
		org := &Organization{Meta: map[string]any{
			"name": "Acme",
			"logo": "https://acme.org/logo.png",
		}}
		c.Assert(org.DisplayName(), qt.Equals, "Acme")
		c.Assert(org.LogoURL(), qt.Equals, "https://acme.org/logo.png")

		// locale map as set in memory by the API write path
		org = &Organization{Meta: map[string]any{
			"name": map[string]string{"default": "Acme"},
			"logo": map[string]string{"default": "https://acme.org/logo.png"},
		}}
		c.Assert(org.DisplayName(), qt.Equals, "Acme")
		c.Assert(org.LogoURL(), qt.Equals, "https://acme.org/logo.png")

		// missing, empty and unexpected shapes
		c.Assert((*Organization)(nil).DisplayName(), qt.Equals, "")
		c.Assert((&Organization{}).DisplayName(), qt.Equals, "")
		c.Assert((&Organization{Meta: map[string]any{}}).LogoURL(), qt.Equals, "")
		c.Assert((&Organization{Meta: map[string]any{"name": 42}}).DisplayName(), qt.Equals, "")
	})

	t.Run("BsonRoundTrip", func(t *testing.T) {
		c := qt.New(t)

		// A locale-map name/logo must survive a BSON round-trip, where nested
		// maps decode as map[string]any instead of their original Go type
		org := Organization{Meta: map[string]any{
			"name": map[string]string{"default": "Acme"},
			"logo": map[string]string{"default": "https://acme.org/logo.png"},
		}}
		raw, err := bson.Marshal(org)
		c.Assert(err, qt.IsNil)
		var decoded Organization
		c.Assert(bson.Unmarshal(raw, &decoded), qt.IsNil)

		c.Assert(decoded.DisplayName(), qt.Equals, "Acme")
		c.Assert(decoded.LogoURL(), qt.Equals, "https://acme.org/logo.png")
	})

	t.Run("DefaultDocumentMapDecode", func(t *testing.T) {
		c := qt.New(t)

		// reproduce the client's decode path (see db/mongo.go): no driver type may
		// reach the accessors, or a `case map[string]any` misses it (#679)
		org := Organization{Meta: map[string]any{
			"name": map[string]string{"default": "Acme"},
			"logo": map[string]string{"default": "https://acme.org/logo.png"},
		}}
		raw, err := bson.Marshal(org)
		c.Assert(err, qt.IsNil)

		dec := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
		dec.DefaultDocumentMap()
		var decoded Organization
		c.Assert(dec.Decode(&decoded), qt.IsNil)

		_, ok := decoded.Meta["name"].(map[string]any)
		c.Assert(ok, qt.IsTrue)

		c.Assert(decoded.DisplayName(), qt.Equals, "Acme")
		c.Assert(decoded.LogoURL(), qt.Equals, "https://acme.org/logo.png")
	})
}
