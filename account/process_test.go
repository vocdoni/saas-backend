package account

import (
	"encoding/json"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/vocdoni/saas-backend/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.vocdoni.io/dvote/api"
	"go.vocdoni.io/proto/build/go/models"
)

func TestElectionStartDuration(t *testing.T) {
	c := qt.New(t)
	now := time.Now()

	// endDate is required
	_, _, err := electionStartDuration(time.Time{}, time.Time{})
	c.Assert(err, qt.ErrorMatches, "endDate is required")

	// future start with a fixed window: scheduled start, exact span
	start := now.Add(time.Hour)
	end := start.Add(2 * time.Hour)
	st, dur, err := electionStartDuration(start, end)
	c.Assert(err, qt.IsNil)
	c.Assert(st, qt.Equals, uint32(start.Unix()))
	c.Assert(dur, qt.Equals, uint32(7200))

	// past start: start immediately (st=0) and end at endDate, so the duration is
	// measured from now (~1h) rather than from startDate (~2h). This is the regression.
	st, dur, err = electionStartDuration(now.Add(-time.Hour), now.Add(time.Hour))
	c.Assert(err, qt.IsNil)
	c.Assert(st, qt.Equals, uint32(0))
	c.Assert(dur > 3590 && dur <= 3600, qt.IsTrue, qt.Commentf("dur=%d (want ~3600, not 7200)", dur))

	// endDate not after startDate
	_, _, err = electionStartDuration(start, start)
	c.Assert(err, qt.ErrorMatches, "endDate must be after startDate")

	// both dates in the past
	_, _, err = electionStartDuration(now.Add(-2*time.Hour), now.Add(-time.Hour))
	c.Assert(err, qt.ErrorMatches, "endDate must be in the future")

	// only endDate, in the future
	st, dur, err = electionStartDuration(time.Time{}, now.Add(time.Hour))
	c.Assert(err, qt.IsNil)
	c.Assert(st, qt.Equals, uint32(0))
	c.Assert(dur > 3590 && dur <= 3600, qt.IsTrue, qt.Commentf("dur=%d", dur))

	// only endDate, in the past
	_, _, err = electionStartDuration(time.Time{}, now.Add(-time.Hour))
	c.Assert(err, qt.ErrorMatches, "endDate must be in the future")
}

// TestBuildNewProcessTxInitialStatus covers the InitialStatus knob on BuildNewProcessTx:
// the default (unset) resolves to READY (historical behaviour), an explicit PAUSED is
// honoured, the caller's Interruptible choice is preserved in every case (PAUSED→READY
// on the vochain has no interruptible requirement, so a paused election is always
// resumable), and any status outside the vochain's NewProcess whitelist is rejected
// without a chain call.
func TestBuildNewProcessTxInitialStatus(t *testing.T) {
	baseParams := func() *db.ElectionParams {
		return &db.ElectionParams{
			EndDate:       time.Now().Add(time.Hour),
			MaxCensusSize: 10,
			ElectionType:  db.ElectionType{Interruptible: false},
		}
	}
	newParams := func(status models.ProcessStatus, interruptible bool) *NewProcessParams {
		ep := baseParams()
		ep.ElectionType.Interruptible = interruptible
		return &NewProcessParams{
			Params:        ep,
			CensusRoot:    []byte{0x01},
			CensusURI:     "https://example.invalid",
			MetadataURL:   "https://example.invalid/meta.json",
			InitialStatus: status,
		}
	}
	a := &Account{} // building reads nothing from the chain

	t.Run("default resolves to READY", func(t *testing.T) {
		c := qt.New(t)
		tx, err := a.BuildNewProcessTx(newParams(models.ProcessStatus_PROCESS_UNKNOWN, false))
		c.Assert(err, qt.IsNil)
		p := tx.GetNewProcess().GetProcess()
		c.Assert(p.GetStatus(), qt.Equals, models.ProcessStatus_READY)
		c.Assert(p.GetMode().GetInterruptible(), qt.IsFalse) // caller's flag honoured
	})

	t.Run("explicit READY honours caller Interruptible", func(t *testing.T) {
		c := qt.New(t)
		tx, err := a.BuildNewProcessTx(newParams(models.ProcessStatus_READY, false))
		c.Assert(err, qt.IsNil)
		p := tx.GetNewProcess().GetProcess()
		c.Assert(p.GetStatus(), qt.Equals, models.ProcessStatus_READY)
		c.Assert(p.GetMode().GetInterruptible(), qt.IsFalse)
	})

	t.Run("PAUSED preserves caller Interruptible=false", func(t *testing.T) {
		c := qt.New(t)
		// PAUSED→READY on the vochain has no interruptible check (see vocdoni-node
		// vochain/state/process.go:SetProcessStatus), so a paused non-interruptible election
		// is not stuck — it can still be unpaused. The builder must not override the caller.
		tx, err := a.BuildNewProcessTx(newParams(models.ProcessStatus_PAUSED, false))
		c.Assert(err, qt.IsNil)
		p := tx.GetNewProcess().GetProcess()
		c.Assert(p.GetStatus(), qt.Equals, models.ProcessStatus_PAUSED)
		c.Assert(p.GetMode().GetInterruptible(), qt.IsFalse)
	})

	t.Run("PAUSED keeps Interruptible when caller asked for it", func(t *testing.T) {
		c := qt.New(t)
		tx, err := a.BuildNewProcessTx(newParams(models.ProcessStatus_PAUSED, true))
		c.Assert(err, qt.IsNil)
		p := tx.GetNewProcess().GetProcess()
		c.Assert(p.GetStatus(), qt.Equals, models.ProcessStatus_PAUSED)
		c.Assert(p.GetMode().GetInterruptible(), qt.IsTrue)
	})

	t.Run("status outside READY/PAUSED whitelist is rejected", func(t *testing.T) {
		c := qt.New(t)
		for _, bad := range []models.ProcessStatus{
			models.ProcessStatus_ENDED,
			models.ProcessStatus_CANCELED,
			models.ProcessStatus_RESULTS,
		} {
			_, err := a.BuildNewProcessTx(newParams(bad, false))
			c.Assert(err, qt.ErrorMatches, `initialStatus must be READY or PAUSED, got .*`,
				qt.Commentf("status=%s", bad))
		}
	})
}

// TestParseInitialStatus covers the wire-string → on-chain enum parser used at the HTTP
// boundary: empty and "READY" (case-insensitive) resolve to READY, "PAUSED" resolves to
// PAUSED, anything else is rejected.
func TestParseInitialStatus(t *testing.T) {
	c := qt.New(t)

	for _, tc := range []struct {
		in   string
		want models.ProcessStatus
	}{
		{"", models.ProcessStatus_READY},
		{"READY", models.ProcessStatus_READY},
		{"ready", models.ProcessStatus_READY},
		{"PAUSED", models.ProcessStatus_PAUSED},
		{"paused", models.ProcessStatus_PAUSED},
	} {
		got, err := ParseInitialStatus(tc.in)
		c.Assert(err, qt.IsNil, qt.Commentf("in=%q", tc.in))
		c.Assert(got, qt.Equals, tc.want, qt.Commentf("in=%q", tc.in))
	}

	for _, bad := range []string{"ENDED", "CANCELED", "RESULTS", "unknown", "1"} {
		_, err := ParseInitialStatus(bad)
		c.Assert(err, qt.ErrorMatches, `initialStatus must be READY or PAUSED, got .*`,
			qt.Commentf("in=%q", bad))
	}
}

// TestNormalizeInitialStatus covers the wire-string → canonical-DB-string normalizer used
// on write: empty and "READY" collapse to "" (default), "PAUSED" stays "PAUSED", anything
// else is rejected via ParseInitialStatus.
func TestNormalizeInitialStatus(t *testing.T) {
	c := qt.New(t)

	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"READY", ""},
		{"ready", ""},
		{"PAUSED", "PAUSED"},
		{"paused", "PAUSED"},
	} {
		got, err := NormalizeInitialStatus(tc.in)
		c.Assert(err, qt.IsNil, qt.Commentf("in=%q", tc.in))
		c.Assert(got, qt.Equals, tc.want, qt.Commentf("in=%q", tc.in))
	}

	_, err := NormalizeInitialStatus("ENDED")
	c.Assert(err, qt.ErrorMatches, `initialStatus must be READY or PAUSED, got .*`)
}

// TestBuildElectionMetadataMeta: the meta block is carried into the metadata document and left out
// when there is none, so two questions with the same content get different metadata URLs only when
// publish stamps their ids.
func TestBuildElectionMetadataMeta(t *testing.T) {
	c := qt.New(t)
	params := &db.ElectionParams{Title: db.MultiLangString{"default": "Q"}}
	plain, err := BuildElectionMetadata(params)
	c.Assert(err, qt.IsNil)
	c.Assert(string(plain), qt.Not(qt.Contains), `"meta"`)
	params.Meta = map[string]any{"questionId": "0123456789abcdef01234567"}
	stamped, err := BuildElectionMetadata(params)
	c.Assert(err, qt.IsNil)
	c.Assert(string(stamped), qt.Contains, `"meta":{"questionId":"0123456789abcdef01234567"}`)
	c.Assert(string(stamped), qt.Not(qt.Equals), string(plain))
}

// TestSetTxNonce covers the nonce the ledger sets on a prepared tx right before signing it.
func TestSetTxNonce(t *testing.T) {
	c := qt.New(t)
	np := &models.Tx{Payload: &models.Tx_NewProcess{NewProcess: &models.NewProcessTx{}}}
	c.Assert(SetTxNonce(np, 7), qt.IsNil)
	c.Assert(np.GetNewProcess().Nonce, qt.Equals, uint32(7))
	sp := &models.Tx{Payload: &models.Tx_SetProcess{SetProcess: &models.SetProcessTx{}}}
	c.Assert(SetTxNonce(sp, 8), qt.IsNil)
	c.Assert(sp.GetSetProcess().Nonce, qt.Equals, uint32(8))
	c.Assert(SetTxNonce(&models.Tx{Payload: &models.Tx_Vote{}}, 1), qt.ErrorMatches, "cannot set the nonce of .*")
}

// TestBuildElectionMetadataProcessText checks that the process title and description land in the
// document as meta.process, that an empty description is left out, and that no meta block is
// written without them.
func TestBuildElectionMetadataProcessText(t *testing.T) {
	c := qt.New(t)
	params := &db.ElectionParams{
		Title: db.MultiLangString{"default": "q"},
		Questions: []db.Question{{
			Title:   db.MultiLangString{"default": "q"},
			Choices: []db.Choice{{Title: db.MultiLangString{"default": "yes"}}},
		}},
	}
	decodeMeta := func() any {
		data, err := BuildElectionMetadata(params)
		c.Assert(err, qt.IsNil)
		got := &api.ElectionMetadata{}
		c.Assert(json.Unmarshal(data, got), qt.IsNil)
		return got.Meta
	}

	c.Assert(decodeMeta(), qt.IsNil)

	params.ProcessTitle = db.MultiLangString{"default": "Assembly", "es": "Asamblea"}
	c.Assert(decodeMeta(), qt.DeepEquals, map[string]any{
		"process": map[string]any{"title": map[string]any{"default": "Assembly", "es": "Asamblea"}},
	})

	params.ProcessDescription = db.MultiLangString{"default": "Yearly"}
	c.Assert(decodeMeta(), qt.DeepEquals, map[string]any{
		"process": map[string]any{
			"title":       map[string]any{"default": "Assembly", "es": "Asamblea"},
			"description": map[string]any{"default": "Yearly"},
		},
	})
}

// TestBuildElectionMetadataNoQuestions checks that a document without questions (a process's
// parent election) writes "questions": [] rather than dropping the key, and no meta block.
func TestBuildElectionMetadataNoQuestions(t *testing.T) {
	c := qt.New(t)
	data, err := BuildElectionMetadata(&db.ElectionParams{Title: db.MultiLangString{"default": "Assembly"}})
	c.Assert(err, qt.IsNil)
	var raw map[string]any
	c.Assert(json.Unmarshal(data, &raw), qt.IsNil)
	c.Assert(raw["questions"], qt.DeepEquals, []any{})
	_, hasMeta := raw["meta"]
	c.Assert(hasMeta, qt.IsFalse)
}

// TestBuildElectionMetadataMediaHashes checks that MediaHashes lands in the document as
// meta.mediaHashes, and that no meta block is written when there is nothing to hash.
func TestBuildElectionMetadataMediaHashes(t *testing.T) {
	c := qt.New(t)
	params := &db.ElectionParams{
		Title:     db.MultiLangString{"default": "t"},
		Header:    "https://saas.example/storage/abc.png",
		StreamURI: "https://youtube.example/watch?v=x",
		Questions: []db.Question{{
			Title:   db.MultiLangString{"default": "q"},
			Choices: []db.Choice{{Title: db.MultiLangString{"default": "yes"}}},
		}},
	}

	data, err := BuildElectionMetadata(params)
	c.Assert(err, qt.IsNil)
	var got api.ElectionMetadata
	c.Assert(json.Unmarshal(data, &got), qt.IsNil)
	c.Assert(got.Meta, qt.IsNil)

	params.MediaHashes = map[string]string{params.Header: "00ff"}
	data, err = BuildElectionMetadata(params)
	c.Assert(err, qt.IsNil)
	got = api.ElectionMetadata{}
	c.Assert(json.Unmarshal(data, &got), qt.IsNil)
	c.Assert(got.Meta, qt.DeepEquals, map[string]any{"mediaHashes": map[string]any{params.Header: "00ff"}})
}

// TestQuestionDisplayMeta checks that a question's free-form metadata is split into its own meta
// (every key but choices) and each choice's entry minus its value, whether it was decoded from
// JSON or from Mongo, and that both reach the document.
func TestQuestionDisplayMeta(t *testing.T) {
	c := qt.New(t)
	metadata := map[string]any{
		"note": "n",
		"choices": bson.A{
			bson.M{"value": int32(1), "description": map[string]any{"default": "B"}, "image": "https://img.example/b.png"},
			map[string]any{"value": float64(0), "image": map[string]any{"default": "https://img.example/a.png"}},
			map[string]any{"description": "no value, dropped"},
			map[string]any{"value": float64(2)},
		},
	}
	questionMeta, choicesMeta := QuestionDisplayMeta(metadata)
	c.Assert(questionMeta, qt.DeepEquals, map[string]any{"note": "n"})
	c.Assert(choicesMeta, qt.DeepEquals, map[uint32]map[string]any{
		0: {"image": map[string]any{"default": "https://img.example/a.png"}},
		1: {"description": map[string]any{"default": "B"}, "image": "https://img.example/b.png"},
	})
	c.Assert(ChoiceImageURLs(choicesMeta[1]), qt.DeepEquals, []string{"https://img.example/b.png"})
	c.Assert(ChoiceImageURLs(map[string]any{
		"image": map[string]any{"default": "https://img.example/d.png", "thumbnail": "https://img.example/t.png"},
	}), qt.DeepEquals, []string{"https://img.example/d.png", "https://img.example/t.png"})

	params := &db.ElectionParams{Questions: []db.Question{{
		Title:       db.MultiLangString{"default": "q"},
		Choices:     []db.Choice{{Value: 0}, {Value: 1}, {Value: 2}},
		Meta:        questionMeta,
		ChoicesMeta: choicesMeta,
	}}}
	data, err := BuildElectionMetadata(params)
	c.Assert(err, qt.IsNil)
	got := &api.ElectionMetadata{}
	c.Assert(json.Unmarshal(data, got), qt.IsNil)
	c.Assert(got.Questions[0].Meta, qt.DeepEquals, map[string]any{"note": "n"})
	c.Assert(got.Questions[0].Choices[0].Meta, qt.DeepEquals, map[string]any{
		"image": map[string]any{"default": "https://img.example/a.png"},
	})
	c.Assert(got.Questions[0].Choices[1].Meta, qt.DeepEquals, map[string]any{
		"description": map[string]any{"default": "B"}, "image": "https://img.example/b.png",
	})
	c.Assert(got.Questions[0].Choices[2].Meta, qt.IsNil)
}

// TestBuildNewProcessTxParent covers the two halves of a process's on-chain link: a parent built
// metadata-only (no vote options, envelope or census, so the chain refuses votes on it) and a
// question election pointing at it through parentProcessId.
func TestBuildNewProcessTxParent(t *testing.T) {
	a := &Account{} // client is not touched when Nonce is set
	parentID := make([]byte, 32)
	parentID[0] = 0x0a
	newParams := func() *NewProcessParams {
		return &NewProcessParams{
			Params: &db.ElectionParams{
				EndDate:       time.Now().Add(time.Hour),
				MaxCensusSize: 10,
				VoteType:      db.VoteType{MaxCount: 1, MaxValue: 1},
				ElectionType:  db.ElectionType{Autostart: true, Interruptible: true},
			},
			CensusRoot:   []byte{0x01},
			CensusURI:    "https://example.invalid",
			MetadataURL:  "https://example.invalid/meta.json",
			MetadataHash: []byte{0x02},
		}
	}

	t.Run("metadata-only parent", func(t *testing.T) {
		c := qt.New(t)
		p := newParams()
		p.MetadataOnly = true
		p.Params.MaxCensusSize = 0
		tx, err := a.BuildNewProcessTx(p)
		c.Assert(err, qt.IsNil)
		proc := tx.GetNewProcess().GetProcess()
		c.Assert(proc.GetVoteOptions(), qt.IsNil)
		c.Assert(proc.GetEnvelopeType(), qt.IsNil)
		c.Assert(proc.GetCensusOrigin(), qt.Equals, models.CensusOrigin(0))
		c.Assert(proc.GetCensusRoot(), qt.HasLen, 0)
		c.Assert(proc.GetCensusURI(), qt.Equals, "")
		c.Assert(proc.GetMaxCensusSize(), qt.Equals, uint64(0))
		c.Assert(proc.GetParentProcessId(), qt.HasLen, 0)
		c.Assert(proc.GetMode().GetAutoStart(), qt.IsTrue)
		c.Assert(proc.GetMetadata(), qt.Equals, p.MetadataURL)
		c.Assert(proc.GetMetadataHash(), qt.DeepEquals, p.MetadataHash)
		c.Assert(proc.GetStatus(), qt.Equals, models.ProcessStatus_READY)
	})

	t.Run("metadata-only parent needs metadata and no parent", func(t *testing.T) {
		c := qt.New(t)
		p := newParams()
		p.MetadataOnly, p.MetadataHash = true, nil
		_, err := a.BuildNewProcessTx(p)
		c.Assert(err, qt.ErrorMatches, `.*requires a metadata URL and hash`)
		p = newParams()
		p.MetadataOnly, p.ParentProcessID = true, parentID
		_, err = a.BuildNewProcessTx(p)
		c.Assert(err, qt.ErrorMatches, `.*cannot have a parent`)
	})

	t.Run("question election links its parent", func(t *testing.T) {
		c := qt.New(t)
		p := newParams()
		p.ParentProcessID = parentID
		tx, err := a.BuildNewProcessTx(p)
		c.Assert(err, qt.IsNil)
		proc := tx.GetNewProcess().GetProcess()
		c.Assert(proc.GetParentProcessId(), qt.DeepEquals, parentID)
		c.Assert(proc.GetVoteOptions(), qt.Not(qt.IsNil))
		c.Assert(proc.GetEnvelopeType(), qt.Not(qt.IsNil))
		c.Assert(proc.GetMaxCensusSize(), qt.Equals, uint64(10))
		c.Assert(proc.GetCensusOrigin(), qt.Equals, models.CensusOrigin_OFF_CHAIN_CA)
	})
}
