package account

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/db"
	"github.com/vocdoni/saas-backend/internal"
	"go.vocdoni.io/dvote/api"
	"go.vocdoni.io/dvote/apiclient"
	"go.vocdoni.io/proto/build/go/models"
)

// electionMetadataVersion is the schema version written into ElectionMetadata.
const electionMetadataVersion = "1.0"

// DefaultElectionType is the metadata type used when ElectionParams.TypeMetadata is nil.
const DefaultElectionType = "single-choice-multiquestion"

const (
	// votesPageTimeout bounds each votes-list page request to the node, matching apiclient's
	// DefaultTimeout for the other node reads.
	votesPageTimeout = 10 * time.Second
	// votesPageLimit is the votes-list page size requested from the node (its MaxItemsPerPage).
	votesPageLimit = 100
)

// electionDocument is the JSON shape of a stored ElectionMetadata document. It shadows Questions
// without omitempty so a document without questions (a process's parent election) still writes
// "questions": [] rather than dropping the key.
type electionDocument struct {
	*api.ElectionMetadata
	Questions []api.Question `json:"questions"`
}

// BuildElectionMetadata maps the high-level ElectionParams into an on-chain
// ElectionMetadata document and returns its JSON encoding. The returned bytes are
// stored content-addressed; their public URL becomes the on-chain process metadata.
func BuildElectionMetadata(params *db.ElectionParams) ([]byte, error) {
	if params == nil {
		return nil, fmt.Errorf("nil election params")
	}
	meta := &api.ElectionMetadata{
		Title:       api.LanguageString(params.Title),
		Version:     electionMetadataVersion,
		Description: api.LanguageString(params.Description),
		Media: api.ProcessMedia{
			Header:    params.Header,
			StreamURI: params.StreamURI,
		},
		Questions: make([]api.Question, 0, len(params.Questions)),
	}
	// Meta is `any`: a nil map set on it would be encoded as null, not omitted
	if m := electionMeta(params); m != nil {
		meta.Meta = m
	}
	if params.TypeMetadata != nil {
		meta.Type = api.ElectionProperties{Name: params.TypeMetadata.Name, Properties: params.TypeMetadata.Properties}
	} else {
		meta.Type = api.ElectionProperties{Name: DefaultElectionType}
	}
	for _, q := range params.Questions {
		question := api.Question{
			Title:       api.LanguageString(q.Title),
			Description: api.LanguageString(q.Description),
			Choices:     make([]api.ChoiceMetadata, 0, len(q.Choices)),
		}
		// a nil map stored in an any would marshal as null rather than be omitted
		if len(q.Meta) > 0 {
			question.Meta = q.Meta
		}
		for _, ch := range q.Choices {
			choice := api.ChoiceMetadata{
				Title: api.LanguageString(ch.Title),
				Value: ch.Value,
			}
			if meta := q.ChoicesMeta[ch.Value]; len(meta) > 0 {
				choice.Meta = meta
			}
			question.Choices = append(question.Choices, choice)
		}
		meta.Questions = append(meta.Questions, question)
	}
	data, err := json.Marshal(&electionDocument{ElectionMetadata: meta, Questions: meta.Questions})
	if err != nil {
		return nil, fmt.Errorf("could not marshal election metadata: %w", err)
	}
	return data, nil
}

// electionMeta builds the document's meta block (params.Meta, meta.process with the heading text
// voting clients show, meta.mediaHashes), or nil when empty. Maps marshal with sorted keys, so the
// same params always produce the same bytes and hash.
func electionMeta(params *db.ElectionParams) map[string]any {
	meta := make(map[string]any, len(params.Meta)+2)
	maps.Copy(meta, params.Meta)
	if len(params.ProcessTitle) > 0 {
		process := map[string]any{"title": api.LanguageString(params.ProcessTitle)}
		if len(params.ProcessDescription) > 0 {
			process["description"] = api.LanguageString(params.ProcessDescription)
		}
		meta["process"] = process
	}
	if len(params.MediaHashes) > 0 {
		meta["mediaHashes"] = params.MediaHashes
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// NewProcessParams bundles the inputs required to build a NewProcess transaction.
type NewProcessParams struct {
	OrgAddress common.Address // organization (entity) that owns the election
	Params     *db.ElectionParams
	CensusRoot []byte // census root: the CSP ECDSA public key, or its blind public key when Anonymous
	CensusURI  string // census endpoint (SaaS CSP base URL)
	// Anonymous selects blind CSP: the election is published with census origin OFF_CHAIN_CA_V2
	// (the CSP blind-signs ballots so it cannot link a signature to the voter). CensusRoot must then
	// be the CSP blind public key. Zk-SNARK anonymous voting (EnvelopeType.Anonymous) is never used.
	Anonymous   bool
	MetadataURL string // public https URL of the stored ElectionMetadata JSON
	// MetadataHash is the SHA-256 of the exact bytes served at MetadataURL. The chain commits it
	// on the process and rejects any vote whose envelope does not attest the same hash.
	MetadataHash []byte
	// InitialStatus is the on-chain status the election is created with. Only READY (the
	// default when unset / PROCESS_UNKNOWN) and PAUSED are accepted, matching the vochain
	// whitelist for NewProcess. PAUSED→READY has no interruptible requirement on the
	// vochain, so a paused election can always be resumed regardless of Mode.Interruptible.
	InitialStatus models.ProcessStatus
	// ParentProcessID is the on-chain id of the metadata-only parent election a question election
	// belongs to, set as Process.parentProcessId: the chain then requires every vote on it to also
	// attest the parent's current metadata hash (VoteEnvelope.parentMetadataHash).
	ParentProcessID []byte
	// MetadataOnly builds a process's parent election as a metadata-only process: no vote options,
	// envelope type or census (CensusRoot, CensusURI, Anonymous and the vote/census params are
	// ignored), only the metadata URI and hash, dates, mode and status. The chain refuses votes on
	// it and charges it no census.
	MetadataOnly bool
}

// ParseInitialStatus turns a wire-level initialStatus string (as carried by the HTTP API and
// persisted on the draft) into the on-chain enum used by NewProcessParams.InitialStatus.
// The empty string resolves to READY, preserving the historical default. Comparison is
// case-insensitive so callers can send "PAUSED" or "paused". Any value other than
// ""/"READY"/"PAUSED" is rejected — the vochain would refuse NewProcess for any other status.
func ParseInitialStatus(s string) (models.ProcessStatus, error) {
	switch strings.ToUpper(s) {
	case "", models.ProcessStatus_READY.String():
		return models.ProcessStatus_READY, nil
	case models.ProcessStatus_PAUSED.String():
		return models.ProcessStatus_PAUSED, nil
	default:
		return 0, fmt.Errorf("initialStatus must be READY or PAUSED, got %q", s)
	}
}

// NormalizeInitialStatus canonicalizes a wire-level initialStatus string for persistence:
// "" and "READY" both collapse to "" (the default), "PAUSED" stays "PAUSED", anything else
// is rejected. Storing "" for the default keeps `initialStatus,omitempty` responses concise
// and gives DB queries a single canonical shape for "not paused".
func NormalizeInitialStatus(s string) (string, error) {
	st, err := ParseInitialStatus(s)
	if err != nil {
		return "", err
	}
	if st == models.ProcessStatus_READY {
		return "", nil
	}
	return st.String(), nil
}

// resolveInitialStatus validates s and returns the on-chain status to publish an election
// with. The zero value (PROCESS_UNKNOWN) resolves to READY, preserving the historical
// behaviour for callers that do not set InitialStatus. Any status other than READY or
// PAUSED is rejected — the vochain refuses the transaction otherwise (see
// vocdoni-node vochain/transaction/election_tx.go).
func resolveInitialStatus(s models.ProcessStatus) (models.ProcessStatus, error) {
	switch s {
	case models.ProcessStatus_PROCESS_UNKNOWN, models.ProcessStatus_READY:
		return models.ProcessStatus_READY, nil
	case models.ProcessStatus_PAUSED:
		return models.ProcessStatus_PAUSED, nil
	default:
		return 0, fmt.Errorf("initialStatus must be READY or PAUSED, got %s", s)
	}
}

// electionStartDuration maps the high-level start/end dates to the on-chain
// StartTime and Duration (seconds). A zero startTime means "start immediately".
// When startDate is already in the past the election starts now and must still
// end at endDate, so the duration is measured from now rather than from
// startDate (which would otherwise overrun endDate).
func electionStartDuration(startDate, endDate time.Time) (startTime, duration uint32, err error) {
	if endDate.IsZero() {
		return 0, 0, fmt.Errorf("endDate is required")
	}
	if !startDate.IsZero() {
		if !endDate.After(startDate) {
			return 0, 0, fmt.Errorf("endDate must be after startDate")
		}
		if startDate.After(time.Now()) {
			// range-check before truncating to the on-chain uint32 types: a wrapped
			// start/duration would otherwise set a bogus election window and could slip a
			// too-long duration under the duration limit (which compares the already-cast value).
			startSec := startDate.Unix()
			dur := endDate.Sub(startDate).Seconds()
			if startSec < 0 || startSec > math.MaxUint32 {
				return 0, 0, fmt.Errorf("startDate out of range")
			}
			if dur < 0 || dur > math.MaxUint32 {
				return 0, 0, fmt.Errorf("duration out of range")
			}
			return uint32(startSec), uint32(dur), nil
		}
	}
	d := time.Until(endDate)
	if d <= 0 {
		return 0, 0, fmt.Errorf("endDate must be in the future")
	}
	if secs := d.Seconds(); secs > math.MaxUint32 {
		return 0, 0, fmt.Errorf("duration out of range")
	}
	return 0, uint32(d.Seconds()), nil
}

// BuildNewProcessTx constructs an unsigned Tx_NewProcess from high-level election
// params. It maps ElectionParams into the on-chain models.Process using a CSP census, and
// always sets EnvelopeType and VoteOptions (the funder needs them to price the tx). The org tx
// ledger sets its nonce when it signs it (SetTxNonce).
func (*Account) BuildNewProcessTx(p *NewProcessParams) (*models.Tx, error) {
	if p == nil || p.Params == nil {
		return nil, fmt.Errorf("nil new process params")
	}
	ep := p.Params
	if p.MetadataOnly {
		// the chain allows a single level: a parent is metadata-only and has no parent itself
		if len(p.ParentProcessID) > 0 {
			return nil, fmt.Errorf("a metadata-only process cannot have a parent")
		}
		if p.MetadataURL == "" || len(p.MetadataHash) == 0 {
			return nil, fmt.Errorf("a metadata-only process requires a metadata URL and hash")
		}
	} else if ep.MaxCensusSize == 0 {
		return nil, fmt.Errorf("maxCensusSize must be greater than zero")
	}
	initialStatus, err := resolveInitialStatus(p.InitialStatus)
	if err != nil {
		return nil, err
	}
	startTime, duration, err := electionStartDuration(ep.StartDate, ep.EndDate)
	if err != nil {
		return nil, err
	}

	// blind CSP publishes under the V2 origin (weight-binding salt); the plain ECDSA CSP stays on
	// the legacy origin. Both are verified on-chain by the CSP verifier.
	censusOrigin := models.CensusOrigin_OFF_CHAIN_CA
	if p.Anonymous {
		censusOrigin = models.CensusOrigin_OFF_CHAIN_CA_V2
	}

	metadataURL := p.MetadataURL
	process := &models.Process{
		EntityId:     p.OrgAddress.Bytes(),
		Status:       initialStatus,
		StartTime:    startTime,
		Duration:     duration,
		Metadata:     &metadataURL,
		MetadataHash: p.MetadataHash,
		Mode: &models.ProcessMode{
			AutoStart:     ep.ElectionType.Autostart,
			Interruptible: ep.ElectionType.Interruptible,
			DynamicCensus: ep.ElectionType.DynamicCensus,
		},
	}
	if !p.MetadataOnly {
		process.ParentProcessId = p.ParentProcessID
		process.CensusOrigin = censusOrigin
		process.CensusRoot = p.CensusRoot
		process.MaxCensusSize = ep.MaxCensusSize
		process.EnvelopeType = &models.EnvelopeType{
			Serial:         false,
			EncryptedVotes: ep.ElectionType.SecretUntilTheEnd,
			UniqueValues:   ep.VoteType.UniqueChoices,
			CostFromWeight: ep.VoteType.CostFromWeight,
		}
		process.VoteOptions = &models.ProcessVoteOptions{
			MaxCount:          ep.VoteType.MaxCount,
			MaxValue:          ep.VoteType.MaxValue,
			MaxVoteOverwrites: ep.VoteType.MaxVoteOverwrites,
			MaxTotalCost:      ep.VoteType.MaxTotalCost,
			CostExponent:      ep.VoteType.CostExponent,
		}
		if p.CensusURI != "" {
			censusURI := p.CensusURI
			process.CensusURI = &censusURI
		}
	}
	return &models.Tx{
		Payload: &models.Tx_NewProcess{
			NewProcess: &models.NewProcessTx{
				Txtype:  models.TxType_NEW_PROCESS,
				Process: process,
			},
		},
	}, nil
}

// SetTxNonce sets the account nonce of an unsigned NewProcess or SetProcess tx: the ledger hands it
// out only when the tx is about to be signed.
func SetTxNonce(tx *models.Tx, nonce uint32) error {
	switch p := tx.GetPayload().(type) {
	case *models.Tx_NewProcess:
		p.NewProcess.Nonce = nonce
	case *models.Tx_SetProcess:
		p.SetProcess.Nonce = nonce
	default:
		return fmt.Errorf("cannot set the nonce of a %T tx", p)
	}
	return nil
}

// BuildSetProcessStatusTx builds an unsigned SET_PROCESS_STATUS transaction that moves the
// on-chain election identified by processID to the given status. The org tx ledger sets its nonce
// when it signs it (SetTxNonce).
func (*Account) BuildSetProcessStatusTx(processID []byte, status models.ProcessStatus) (*models.Tx, error) {
	if len(processID) == 0 {
		return nil, fmt.Errorf("empty process id")
	}
	st := status
	return &models.Tx{
		Payload: &models.Tx_SetProcess{
			SetProcess: &models.SetProcessTx{
				Txtype:    models.TxType_SET_PROCESS_STATUS,
				ProcessId: processID,
				Status:    &st,
			},
		},
	}, nil
}

// BuildSetProcessDurationTx builds an unsigned SET_PROCESS_DURATION transaction that sets the
// on-chain election identified by processID to last duration seconds from its start time. The org tx
// ledger sets its nonce when it signs it (SetTxNonce).
func (*Account) BuildSetProcessDurationTx(processID []byte, duration uint32) (*models.Tx, error) {
	if len(processID) == 0 {
		return nil, fmt.Errorf("empty process id")
	}
	return &models.Tx{
		Payload: &models.Tx_SetProcess{
			SetProcess: &models.SetProcessTx{
				Txtype:    models.TxType_SET_PROCESS_DURATION,
				ProcessId: processID,
				Duration:  &duration,
			},
		},
	}, nil
}

// BuildSetProcessCensusTx builds an unsigned SET_PROCESS_CENSUS transaction that raises a published
// election's maxCensusSize (keeping its census root/URI). The chain accepts a size increase without
// DynamicCensus as long as the new size is not smaller than the current one; resend the existing
// censusRoot/censusURI so they are preserved rather than cleared. The org tx ledger sets its nonce
// when it signs it (SetTxNonce).
func (*Account) BuildSetProcessCensusTx(processID, censusRoot []byte, censusURI string, maxCensusSize uint64,
) (*models.Tx, error) {
	if len(processID) == 0 {
		return nil, fmt.Errorf("empty process id")
	}
	uri := censusURI
	size := maxCensusSize
	return &models.Tx{
		Payload: &models.Tx_SetProcess{
			SetProcess: &models.SetProcessTx{
				Txtype:     models.TxType_SET_PROCESS_CENSUS,
				ProcessId:  processID,
				CensusRoot: censusRoot,
				CensusURI:  &uri,
				CensusSize: &size,
			},
		},
	}, nil
}

// SetProcessMetadataParams bundles the inputs of a SET_PROCESS_METADATA transaction.
type SetProcessMetadataParams struct {
	ProcessID []byte // on-chain election id
	// MetadataURL is the public URL of the new ElectionMetadata document; the chain accepts 1 to
	// 2083 bytes.
	MetadataURL string
	// MetadataHash is the SHA-256 of the exact bytes served at MetadataURL; every vote cast after
	// the update must attest it.
	MetadataHash []byte
}

// BuildSetProcessMetadataTx builds an unsigned SET_PROCESS_METADATA transaction that repoints a
// published election at a new metadata document and hash. The chain accepts it only while the
// election is READY or PAUSED, and rejects one carrying the URL and hash it already has. The ledger
// sets its nonce (SetTxNonce).
func (*Account) BuildSetProcessMetadataTx(p *SetProcessMetadataParams) (*models.Tx, error) {
	if p == nil || len(p.ProcessID) == 0 {
		return nil, fmt.Errorf("empty process id")
	}
	if p.MetadataURL == "" || len(p.MetadataHash) == 0 {
		return nil, fmt.Errorf("metadata url and hash are required")
	}
	metadataURL := p.MetadataURL
	return &models.Tx{
		Payload: &models.Tx_SetProcess{
			SetProcess: &models.SetProcessTx{
				Txtype:       models.TxType_SET_PROCESS_METADATA,
				ProcessId:    p.ProcessID,
				Metadata:     &metadataURL,
				MetadataHash: p.MetadataHash,
			},
		},
	}, nil
}

// Election fetches the current on-chain state of the election (process) with
// the given id from the Vochain.
func (a *Account) Election(processID []byte) (*api.Election, error) {
	election, err := a.client.Election(processID)
	if err != nil {
		return nil, fmt.Errorf("could not fetch election %x: %w", processID, err)
	}
	return election, nil
}

// ElectionMemos pages every vote of the on-chain election with the given id and returns each
// non-empty voter memo cast alongside the open choice, one entry per matching vote (so a memo
// cast N times appears N times). A memo rides on the whole vote, so we correlate it to a choice
// via the vote package: the votes-list page carries the memo but not the package, so for each
// memo-carrying vote we fetch the single vote (which the node decrypts at RESULTS) and keep the
// memo only if selectsOpen reports its decoded values selected the open choice (the predicate
// owns the ballot layout — see OpenChoiceMatcher). Votes are listed through the node's
// GET /votes?electionId={id}&page={n}&limit={votesPageLimit}; the loop stops on the last page,
// which the node marks with a nil pagination.nextPage (an empty page also stops it, as a
// safeguard). The node pages newest-first with an offset, so a vote cast while paging shifts
// older votes onto the next page: votes are deduplicated by id so such a vote counts once.
// Paging stops with ctx's error once ctx is done.
//
// ponytail: pages the whole election and does one extra GET per memo-carrying vote (N+1); fine for the
// manager-only memo resolution folded into the results reads. Add saas-side pagination / a bounded
// fetch pool if a process ever accumulates memos in the millions.
func (a *Account) ElectionMemos(ctx context.Context, electionID []byte,
	selectsOpen func(votes []int) bool,
) ([]string, error) {
	var memos []string
	seen := make(map[string]struct{})
	for page := 0; ; page++ {
		list, err := a.votesPage(ctx, electionID, page)
		if err != nil {
			return nil, err
		}
		for _, v := range list.Votes {
			if _, dup := seen[string(v.VoteID)]; dup {
				continue
			}
			seen[string(v.VoteID)] = struct{}{}
			if len(v.Memo) == 0 {
				continue
			}
			// the per-vote fetch goes through apiclient, which takes no context
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("could not fetch memos of election %x: %w", electionID, err)
			}
			votes, err := a.voteSelectedValues(internal.HexBytes(v.VoteID))
			if err != nil {
				// the list page and the per-vote fetch can disagree transiently (indexing lag), so a
				// vote the chain does not know yet only drops its own memo, not the whole list.
				if errors.Is(err, ErrVoteNotFound) {
					continue
				}
				return nil, err
			}
			if selectsOpen(votes) {
				memos = append(memos, string(v.Memo))
			}
		}
		if len(list.Votes) == 0 || list.Pagination == nil || list.Pagination.NextPage == nil {
			return memos, nil
		}
	}
}

// votesPage fetches one page of the node's votes list for the given election
// (GET /votes?electionId={id}&page={page}&limit={votesPageLimit}), bounded by votesPageTimeout
// within ctx.
func (a *Account) votesPage(ctx context.Context, electionID []byte, page int) (*api.VotesList, error) {
	u, err := url.Parse(a.apiEndpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid node API endpoint %q: %w", a.apiEndpoint, err)
	}
	u = u.JoinPath("votes")
	u.RawQuery = url.Values{
		"electionId": {internal.HexBytes(electionID).String()},
		"page":       {strconv.Itoa(page)},
		"limit":      {strconv.Itoa(votesPageLimit)},
	}.Encode()
	ctx, cancel := context.WithTimeout(ctx, votesPageTimeout)
	defer cancel()
	list := &api.VotesList{}
	if err := getJSON(ctx, u.String(), list); err != nil {
		return nil, fmt.Errorf("could not fetch votes page %d of election %x: %w", page, electionID, err)
	}
	return list, nil
}

// voteSelectedValues fetches a single vote by its id and returns the choice values it selected
// (VotePackage.Votes). The node decrypts the package for encrypted elections once keys are revealed
// (RESULTS); if the package is still opaque/absent it returns no values, so the caller drops the memo.
func (a *Account) voteSelectedValues(voteID internal.HexBytes) ([]int, error) {
	vote, err := a.VoteByNullifier(voteID)
	if err != nil {
		return nil, err
	}
	if len(vote.VotePackage) == 0 {
		return nil, nil
	}
	var pkg struct {
		Votes []int `json:"votes"`
	}
	if err := json.Unmarshal(vote.VotePackage, &pkg); err != nil {
		return nil, nil // opaque/encrypted package: no selectable values, memo is dropped
	}
	return pkg.Votes, nil
}

// ErrVoteNotFound is returned by VoteByNullifier when the chain has no vote with the
// given nullifier. It is a distinct sentinel because "the chain does not know this vote"
// is an answer, while any other failure means the chain could not be asked.
var ErrVoteNotFound = fmt.Errorf("vote not found")

// VoteByNullifier fetches an on-chain vote by its nullifier (voteID) from the Vochain,
// returning ErrVoteNotFound when the chain does not know it. The node keys this lookup on
// the nullifier alone — unlike its /votes/verify route, which also needs the election id —
// so a caller holding only a nullifier can still resolve the vote and the election it
// belongs to. There is no apiclient wrapper for it, hence the raw request.
func (a *Account) VoteByNullifier(nullifier []byte) (*api.Vote, error) {
	resp, code, err := a.client.Request(apiclient.HTTPGET, nil, "votes", hex.EncodeToString(nullifier))
	if err != nil {
		return nil, fmt.Errorf("could not fetch vote %x: %w", nullifier, err)
	}
	switch code {
	case http.StatusOK:
		vote := &api.Vote{}
		if err := json.Unmarshal(resp, vote); err != nil {
			return nil, fmt.Errorf("could not decode vote %x: %w", nullifier, err)
		}
		return vote, nil
	case http.StatusNotFound:
		return nil, ErrVoteNotFound
	default:
		return nil, fmt.Errorf("could not fetch vote %x: status %d (%s)", nullifier, code, resp)
	}
}

// ElectionEncryptionKeys fetches the encryption public keys of the on-chain election with
// the given id. Only encrypted (secretUntilTheEnd) elections publish keys, and only after
// the keykeepers have done so, so the returned slice may be empty for a freshly created
// election. The node also returns private keys once the election ends; those are never
// needed for voting and are deliberately ignored here.
func (a *Account) ElectionEncryptionKeys(processID []byte) ([]db.EncryptionKey, error) {
	ek, err := a.client.ElectionKeys(processID)
	if err != nil {
		return nil, fmt.Errorf("could not fetch election keys %x: %w", processID, err)
	}
	keys := make([]db.EncryptionKey, 0, len(ek.PublicKeys))
	for _, k := range ek.PublicKeys {
		keys = append(keys, db.EncryptionKey{Index: k.Index, Key: internal.HexBytes(k.Key)})
	}
	return keys, nil
}
