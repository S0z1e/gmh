package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
)

const usageChainStateFile = "usage-chain.json"

var errInvalidUsageChainState = errors.New("invalid usage chain state")

// usageChainTipWriteFault, when set by tests, fails writeUsageChainTipInRoot
// before persisting usage-chain.json. Production leaves it nil.
var usageChainTipWriteFault func() error

// usageChain is continuity evidence for one journal record. A deleted middle
// record breaks the chain even when every remaining line is valid JSON.
// The record bytes are wrapped, not remarshaled, so the checksum is the hash
// of the exact attempt that was appended.
//
// Line 0 (the journal header) is written unsealed without a chain envelope so
// headers created at initialization or quarantine carry-forward and old
// unchained prefixes can precede sequence 1 (which always has Previous == "").
// Header tampering and tail truncation are instead detected via usage-chain.json
// in the session output directory, which records header_digest alongside the
// latest sealed sequence and digest.
type usageChain struct {
	Version  int    `json:"version"`
	Sequence int64  `json:"sequence"`
	Previous string `json:"previous"`
	Record   string `json:"record"`
}

// usageChainTip persists the latest sealed chain position and header digest for
// usage.jsonl inside the same output family directory. It detects external tail
// truncation, chain replacement, and header modification on usage.jsonl alone,
// but uses unkeyed SHA-256 in the local session directory and cannot resist an
// adversary with write access who also rewrites or deletes usage-chain.json.
type usageChainTip struct {
	Version      int    `json:"version"`
	Sequence     int64  `json:"sequence"`
	Digest       string `json:"digest,omitempty"`
	HeaderDigest string `json:"header_digest,omitempty"`
}

type sealedUsageRecord struct {
	Chain  *usageChain     `json:"chain,omitempty"`
	Record json.RawMessage `json:"record,omitempty"`
}

func hashUsageRecord(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isHexSHA256(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (t usageChainTip) validate() error {
	if t.Version != 1 || t.Sequence < 0 {
		return fmt.Errorf("%w: invalid version or sequence", errInvalidUsageChainState)
	}
	if (t.Sequence == 0) != (t.Digest == "") {
		return fmt.Errorf("%w: inconsistent sequence and digest", errInvalidUsageChainState)
	}
	if t.Digest != "" && !isHexSHA256(t.Digest) {
		return fmt.Errorf("%w: malformed digest", errInvalidUsageChainState)
	}
	if t.HeaderDigest != "" && !isHexSHA256(t.HeaderDigest) {
		return fmt.Errorf("%w: malformed header digest", errInvalidUsageChainState)
	}
	return nil
}

func readUsageChainTipInRoot(familyRoot *os.Root) (*usageChainTip, bool, error) {
	info, err := checkRootRegularOrMissing(familyRoot, usageChainStateFile, "usage chain state")
	if err != nil || info == nil {
		return nil, false, err
	}
	f, err := familyRoot.OpenFile(usageChainStateFile, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return nil, true, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 4096+1))
	stat, statErr := f.Stat()
	linkErr := checkTranscriptLinks(f)
	closeErr := f.Close()
	if readErr != nil || statErr != nil || linkErr != nil || closeErr != nil {
		return nil, true, errors.Join(readErr, statErr, linkErr, closeErr)
	}
	if !stat.Mode().IsRegular() {
		return nil, true, fmt.Errorf("usage chain state %s is not a regular file", usageChainStateFile)
	}
	if len(data) > 4096 {
		return nil, true, fmt.Errorf("%w: exceeds size limit", errInvalidUsageChainState)
	}
	var tip usageChainTip
	if err := json.Unmarshal(data, &tip); err != nil {
		return nil, true, fmt.Errorf("%w: %v", errInvalidUsageChainState, err)
	}
	if err := tip.validate(); err != nil {
		return nil, true, err
	}
	return &tip, true, nil
}

func writeUsageChainTipInRoot(familyRoot *os.Root, tip usageChainTip) error {
	if err := tip.validate(); err != nil {
		return err
	}
	if testing.Testing() && usageChainTipWriteFault != nil {
		if err := usageChainTipWriteFault(); err != nil {
			return err
		}
	}
	return writePrivateJSONInRoot(familyRoot, usageChainStateFile, tip)
}

func (s *Store) readUsageChainTipLocked() (*usageChainTip, bool, error) {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer familyRoot.Close()
	return readUsageChainTipInRoot(familyRoot)
}

func (s *Store) writeUsageChainTipLocked(tip usageChainTip) error {
	familyRoot, _, err := s.openUsageFamilyRootLocked(false)
	if err != nil {
		return err
	}
	defer familyRoot.Close()
	return writeUsageChainTipInRoot(familyRoot, tip)
}

func readUsageHeaderDigestInRoot(familyRoot *os.Root, name string) (string, error) {
	f, err := familyRoot.OpenFile(name, os.O_RDONLY|imageBlobReadFlags, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 64<<10)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("usage journal %s has no header", name)
	}
	line := append(append([]byte(nil), sc.Bytes()...), '\n')
	return hashUsageRecord(line), nil
}

func sealUsageRecord(data []byte, sequence int64, previous string) ([]byte, string, error) {
	if sequence < 1 || (sequence == 1) != (previous == "") {
		return nil, "", fmt.Errorf("invalid usage chain position")
	}
	if !json.Valid(data) {
		return nil, "", fmt.Errorf("usage record is not valid JSON")
	}
	// Canonicalize record bytes first so hashUsageRecord matches the exact bytes
	// emitted inside sealedUsageRecord.Record after json.Marshal compacts/escapes them.
	canonical, err := json.Marshal(json.RawMessage(data))
	if err != nil {
		return nil, "", err
	}
	sealed, err := json.Marshal(sealedUsageRecord{
		Chain:  &usageChain{Version: 1, Sequence: sequence, Previous: previous, Record: hashUsageRecord(canonical)},
		Record: json.RawMessage(canonical),
	})
	if err != nil {
		return nil, "", err
	}
	return sealed, hashUsageRecord(sealed), nil
}

// unwrapUsageRecord returns the attempt JSON and, when the line is chained,
// its chain and the digest of the sealed line. Lines written before chaining
// are returned unchanged with a nil chain.
func unwrapUsageRecord(line []byte) (record []byte, chain *usageChain, digest string, err error) {
	var sealed sealedUsageRecord
	if err := json.Unmarshal(line, &sealed); err != nil {
		return nil, nil, "", fmt.Errorf("invalid usage journal record")
	}
	if sealed.Chain == nil {
		return line, nil, "", nil
	}
	if sealed.Chain.Version != 1 || sealed.Chain.Sequence < 1 || len(sealed.Record) == 0 || !json.Valid(sealed.Record) {
		return nil, sealed.Chain, "", fmt.Errorf("invalid usage chain")
	}
	if sealed.Chain.Record != hashUsageRecord(sealed.Record) {
		return nil, sealed.Chain, "", fmt.Errorf("usage record checksum mismatch")
	}
	return sealed.Record, sealed.Chain, hashUsageRecord(line), nil
}

func linkUsageChain(chain *usageChain, want int64, previous string, chainStarted bool) error {
	if chain == nil {
		if chainStarted {
			return fmt.Errorf("usage journal discontinuity at sequence %d", want)
		}
		return nil
	}
	if !chainStarted {
		if chain.Sequence != 1 || chain.Previous != "" {
			return fmt.Errorf("usage journal discontinuity at sequence %d", chain.Sequence)
		}
		return nil
	}
	if chain.Sequence != want || chain.Previous != previous {
		return fmt.Errorf("usage journal discontinuity at sequence %d", chain.Sequence)
	}
	return nil
}
