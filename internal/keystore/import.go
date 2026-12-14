package keystore

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ImportBatch is one bulk key load: the keys of many cards, typically from a
// SIM vendor's output file.
type ImportBatch struct {
	// Source names where the keys come from (a file name); stored with every
	// key with the batch ID and line.
	Source string
	// CreatedBy names who loaded it (an API key name); stored with the batch.
	CreatedBy string
	Cards     []CardKeys
}

// CardKeys are the keys of one card, found by ICCID.
type CardKeys struct {
	ICCID   string
	IMSI    string // optional; must match the card's when given
	Line    int    // source line, for errors and provenance
	Keysets []Keyset
}

// Keyset is the keys of one key version number.
type Keyset struct {
	KVN    int
	Status string // active (default), pending or retired
	Keys   []Key
}

// Key is one key: its value in clear (Value) or under a transport key
// (Wrapped), exactly one of the two.
type Key struct {
	KID       int
	Type      string // scp80_kic, scp80_kid, scp80_kik, scp81_psk, scp81_dek
	Usage     string // optional; must match the type
	Algorithm string // des or aes for SCP80 keys; implied for scp81_*
	Value     []byte
	Wrapped   *TransportWrapped
	KCV       []byte // optional 3-byte check value as received
	KCVMethod string // optional: aes_zero, aes_01, des_zero, sha1 (any that fits the algorithm if empty)
	Line      int    // optional; defaults to the card's line
}

// TransportWrapped is a key value encrypted under a named transport key.
type TransportWrapped struct {
	TransportKeyRef string
	Alg             string // aes-ecb, aes-cbc, 3des-ecb, 3des-cbc (CBC with zero IV, no padding)
	Ciphertext      []byte
}

// ImportMode says what happens to a key that already exists.
type ImportMode string

// Import modes.
const (
	ModeInsertOnly ImportMode = "insert-only" // an existing (card, KVN, KID) rejects the batch
	ModeUpsert     ImportMode = "upsert"      // an existing key is replaced
)

// ImportOptions control ImportCards.
type ImportOptions struct {
	Mode ImportMode
	// VerifyKCV requires a KCV on every key. A KCV that is given is always
	// checked against the (unwrapped) value.
	VerifyKCV bool
	// DryRun validates everything, including existing keys, and writes nothing.
	DryRun bool
}

// ImportResult reports an import. On rejection nothing was written and
// Errors says why, by line.
type ImportResult struct {
	BatchID    string        `json:"batch_id,omitempty"`
	DryRun     bool          `json:"dry_run"`
	Cards      int           `json:"cards"`
	Keys       int           `json:"keys"`
	Inserted   int           `json:"inserted"`
	Updated    int           `json:"updated"`
	Results    []CardResult  `json:"results"`
	ErrorCount int           `json:"error_count"`
	Errors     []ImportError `json:"errors"`
}

// CardResult is the outcome for one card: inserted (all keys new), updated
// (some replaced) or rejected. In a dry run it is what would happen.
type CardResult struct {
	ICCID    string `json:"iccid"`
	Line     int    `json:"line,omitempty"`
	CardID   string `json:"card_id,omitempty"`
	Status   string `json:"status"`
	Inserted int    `json:"inserted"`
	Updated  int    `json:"updated"`
}

// ImportError is one problem, by source line. It never holds key material.
type ImportError struct {
	Line    int    `json:"line,omitempty"`
	ICCID   string `json:"iccid,omitempty"`
	KVN     int    `json:"kvn,omitempty"`
	KID     int    `json:"kid,omitempty"`
	Message string `json:"message"`
}

// ErrImportRejected is returned (with the result) when any card or key is
// invalid: the whole batch was rolled back.
var ErrImportRejected = errors.New("keystore: import rejected")

// MaxImportErrors caps the errors listed in a result (ErrorCount has them all).
const MaxImportErrors = 1000

type pendingCard struct {
	in     *CardKeys
	res    *CardResult
	id     uuid.UUID
	rows   []*keyRow
	lines  []int
	hasPSK bool
	dup    bool // repeats an earlier card of the batch
}

// ImportCards loads the keys of many cards in one transaction: all or
// nothing. Each value is unwrapped from its transport key if needed, its
// KCV checked, then wrapped under the master key with the row-binding AAD.
func (s *Store) ImportCards(ctx context.Context, b ImportBatch, o ImportOptions) (*ImportResult, error) {
	if o.Mode == "" {
		o.Mode = ModeInsertOnly
	}
	if o.Mode != ModeInsertOnly && o.Mode != ModeUpsert {
		return nil, fmt.Errorf("keystore: mode must be insert-only or upsert")
	}
	res := &ImportResult{DryRun: o.DryRun, Cards: len(b.Cards), Results: make([]CardResult, len(b.Cards))}
	fail := func(line int, iccid string, kvn, kid int, format string, args ...any) {
		res.ErrorCount++
		if len(res.Errors) < MaxImportErrors {
			res.Errors = append(res.Errors, ImportError{Line: line, ICCID: iccid, KVN: kvn, KID: kid, Message: fmt.Sprintf(format, args...)})
		}
	}
	if len(b.Cards) == 0 {
		fail(0, "", 0, 0, "the batch has no cards")
		return res, ErrImportRejected
	}

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Cards by ICCID.
		cards := make([]*pendingCard, len(b.Cards))
		seen := make(map[string]int, len(b.Cards))
		iccids := make([]string, 0, len(b.Cards))
		for i := range b.Cards {
			c := &b.Cards[i]
			c.ICCID = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(c.ICCID), " ", ""))
			res.Results[i] = CardResult{ICCID: c.ICCID, Line: c.Line}
			cards[i] = &pendingCard{in: c, res: &res.Results[i]}
			if prev, dup := seen[c.ICCID]; dup {
				fail(c.Line, c.ICCID, 0, 0, "ICCID repeated (first at line %d)", b.Cards[prev].Line)
				cards[i].dup = true
				continue
			}
			seen[c.ICCID] = i
			iccids = append(iccids, c.ICCID)
		}
		var found []struct {
			ID    uuid.UUID `gorm:"column:id"`
			ICCID string    `gorm:"column:iccid"`
			IMSI  string    `gorm:"column:imsi"`
		}
		if err := tx.Raw(`SELECT id, iccid, imsi FROM cards WHERE iccid = ANY(?::text[])`, pgTextArray(iccids)).Scan(&found).Error; err != nil {
			return fmt.Errorf("keystore: find cards: %w", err)
		}
		byICCID := make(map[string]int, len(found))
		for i, f := range found {
			byICCID[f.ICCID] = i
		}
		ids := make([]string, 0, len(found))
		for _, pc := range cards {
			c := pc.in
			if pc.dup {
				continue
			}
			fi, ok := byICCID[c.ICCID]
			if !ok {
				fail(c.Line, c.ICCID, 0, 0, "no card with this ICCID")
				continue
			}
			if c.IMSI != "" && strings.TrimSpace(c.IMSI) != found[fi].IMSI {
				fail(c.Line, c.ICCID, 0, 0, "IMSI does not match the card's")
				continue
			}
			pc.id = found[fi].ID
			pc.res.CardID = pc.id.String()
			ids = append(ids, pc.id.String())
		}

		// Existing keys of those cards.
		var existing []struct {
			CardID uuid.UUID `gorm:"column:card_id"`
			KVN    int       `gorm:"column:kvn"`
			KID    int       `gorm:"column:kid"`
		}
		if len(ids) > 0 {
			if err := tx.Raw(`SELECT card_id, kvn, kid FROM card_keys WHERE card_id = ANY(?::uuid[])`, "{"+strings.Join(ids, ",")+"}").
				Scan(&existing).Error; err != nil {
				return fmt.Errorf("keystore: existing keys: %w", err)
			}
		}
		type slot struct {
			card     uuid.UUID
			kvn, kid int
		}
		exists := make(map[slot]bool, len(existing))
		for _, e := range existing {
			exists[slot{e.CardID, e.KVN, e.KID}] = true
		}

		// Validate, unwrap, check, wrap.
		for _, pc := range cards {
			if pc.id == uuid.Nil {
				continue
			}
			c := pc.in
			inBatch := map[[2]int]bool{}
			if len(c.Keysets) == 0 {
				fail(c.Line, c.ICCID, 0, 0, "no keys")
			}
			for _, ks := range c.Keysets {
				if len(ks.Keys) == 0 {
					fail(c.Line, c.ICCID, ks.KVN, 0, "key set without keys")
				}
				for _, k := range ks.Keys {
					line := k.Line
					if line == 0 {
						line = c.Line
					}
					bad := func(format string, args ...any) { fail(line, c.ICCID, ks.KVN, k.KID, format, args...) }
					if inBatch[[2]int{ks.KVN, k.KID}] {
						bad("key repeated in the batch")
						continue
					}
					inBatch[[2]int{ks.KVN, k.KID}] = true
					if exists[slot{pc.id, ks.KVN, k.KID}] && o.Mode == ModeInsertOnly {
						bad("the card already has this key (use mode upsert to replace it)")
						continue
					}
					if o.VerifyKCV && len(k.KCV) == 0 {
						bad("KCV missing (verify_kcv is on)")
						continue
					}
					value, err := s.keyValue(&k)
					if err != nil {
						bad("%v", err)
						continue
					}
					row, err := s.sealRow(pc.id, ks.KVN, k.KID, k.Type, k.Usage, k.Algorithm, value, k.KCV, k.KCVMethod, ks.Status)
					if k.Wrapped != nil {
						clear(value)
					}
					if err != nil {
						bad("%v", err)
						continue
					}
					pc.rows = append(pc.rows, row)
					pc.lines = append(pc.lines, line)
					pc.hasPSK = pc.hasPSK || row.KeyType == TypePSK
					if exists[slot{pc.id, ks.KVN, k.KID}] {
						pc.res.Updated++
					} else {
						pc.res.Inserted++
					}
				}
			}
		}

		// Outcome per card.
		bad := map[string]bool{}
		for _, e := range res.Errors {
			bad[e.ICCID] = true
		}
		for _, pc := range cards {
			res.Keys += len(pc.rows)
			switch {
			case bad[pc.in.ICCID]:
				pc.res.Status = "rejected"
			case pc.res.Updated > 0:
				pc.res.Status = "updated"
			default:
				pc.res.Status = "inserted"
			}
			res.Inserted += pc.res.Inserted
			res.Updated += pc.res.Updated
		}
		if res.ErrorCount > 0 {
			return ErrImportRejected
		}
		if o.DryRun {
			return errDryRun
		}

		// Write.
		var bid string
		if err := tx.Raw(`INSERT INTO key_import_batches (source, mode, verify_kcv, cards, keys, created_by)
			VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, b.Source, string(o.Mode), o.VerifyKCV, len(cards), res.Keys, nullString(b.CreatedBy)).
			Scan(&bid).Error; err != nil {
			return fmt.Errorf("keystore: record batch: %w", err)
		}
		batchID, err := uuid.Parse(bid)
		if err != nil {
			return err
		}
		var rows []*keyRow
		var pskCards []uuid.UUID
		src := b.Source
		for _, pc := range cards {
			for i, r := range pc.rows {
				r.BatchID = &batchID
				r.SourceFile = &src
				if pc.lines[i] > 0 {
					l := pc.lines[i]
					r.SourceLine = &l
				}
				rows = append(rows, r)
			}
			if pc.hasPSK {
				pskCards = append(pskCards, pc.id)
			}
		}
		if err := writeRows(ctx, tx, rows, o.Mode == ModeUpsert); err != nil {
			return err
		}
		if err := followKeysets(tx, cards); err != nil {
			return err
		}
		if len(pskCards) > 0 {
			if err := s.runPSKHooks(ctx, tx, pskCards); err != nil {
				return err
			}
		}
		res.BatchID = batchID.String()
		return nil
	})
	switch {
	case errors.Is(err, errDryRun):
		return res, nil
	case errors.Is(err, ErrImportRejected):
		return res, ErrImportRejected
	case err != nil:
		return nil, err
	}
	return res, nil
}

var errDryRun = errors.New("dry run")

// keyValue returns the clear value of an import key.
func (s *Store) keyValue(k *Key) ([]byte, error) {
	switch {
	case k.Wrapped != nil && k.Value != nil:
		return nil, errors.New("give value or wrapped, not both")
	case k.Wrapped != nil:
		if s.transport == nil {
			return nil, errors.New("no transport keys are configured")
		}
		v, err := s.transport.UnwrapTransport(k.Wrapped.TransportKeyRef, k.Wrapped.Alg, k.Wrapped.Ciphertext)
		if err != nil {
			return nil, fmt.Errorf("transport unwrap: %w", err)
		}
		return v, nil
	case len(k.Value) == 0:
		return nil, errors.New("value or wrapped is required")
	}
	return k.Value, nil
}

func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// pgTextArray renders a Postgres text[] literal of digit strings.
func pgTextArray(ss []string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, s := range ss {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

// followKeysets moves each imported card that has no active KIc and KID in
// its own key set (cards.kvn) to its lowest set that has both, so a card
// whose keys arrive in another set than 1 can be reached right away. A card
// that works with its set keeps it: moving it is a key rotation.
func followKeysets(tx *gorm.DB, cards []*pendingCard) error {
	ids := make([]string, 0, len(cards))
	for _, pc := range cards {
		if pc.id != uuid.Nil && !pc.dup {
			ids = append(ids, pc.id.String())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return tx.Exec(`WITH complete AS (
			SELECT card_id, kvn FROM card_keys
			WHERE card_id = ANY(?::uuid[]) AND status = 'active' AND kvn BETWEEN 1 AND 15 AND key_type IN ('scp80_kic', 'scp80_kid')
			GROUP BY card_id, kvn HAVING count(DISTINCT key_type) = 2
		), lowest AS (SELECT card_id, min(kvn) AS kvn FROM complete GROUP BY card_id)
		UPDATE cards c SET kvn = lowest.kvn FROM lowest
		WHERE c.id = lowest.card_id AND c.kvn <> lowest.kvn
		  AND NOT EXISTS (SELECT 1 FROM complete WHERE complete.card_id = c.id AND complete.kvn = c.kvn)`,
		"{"+strings.Join(ids, ",")+"}").Error
}
