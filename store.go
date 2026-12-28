package payment

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Charge is an authorised payment the caller named with a reference, so it can later be refunded.
type Charge struct {
	Reference string    `json:"reference"`
	Amount    Money     `json:"amount"`             // read exactly, including records written as floats
	Currency  string    `json:"currency,omitempty"` // empty: USD (recorded before currencies)
	At        time.Time `json:"at"`
}

// record is one line of the store's log: a charge or a refund.
type record struct {
	Charge *Charge `json:"charge,omitempty"`
	Refund *Refund `json:"refund,omitempty"`
}

// Store keeps charges and refunds by reference. With a path, every change is appended to that file and synced
// before it is reported, and the file is read back at start, so a refund is paid once even across restarts. The
// file is for one payment process: run a single replica (two would each have their own file).
// Records whose charge is older than the retention are dropped when the store is opened.
type Store struct {
	mu      sync.Mutex
	file    *os.File
	charges map[string]Charge
	refunds map[string]Refund
	// refunded is the total refunded so far per charge reference (all its refunds), kept up to date with refunds.
	refunded map[string]Money
}

// NewMemoryStore keeps records in memory only (tests).
func NewMemoryStore() *Store {
	return &Store{charges: map[string]Charge{}, refunds: map[string]Refund{}, refunded: map[string]Money{}}
}

// OpenStore loads the log at path (creating it if needed), drops records past the retention, rewrites the
// file compacted, and keeps it open for appending.
func OpenStore(path string, retention time.Duration, now time.Time) (*Store, error) {
	s := NewMemoryStore()
	if f, err := os.Open(path); err == nil {
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		line := 0
		for scanner.Scan() {
			line++
			var r record
			if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
				// A torn last line (crash while writing) was never reported as done: skip it. Anything else is damage.
				if !scanner.Scan() {
					break
				}
				f.Close()
				return nil, fmt.Errorf("payment store %s: line %d is damaged: %v", path, line, err)
			}
			if r.Charge != nil {
				s.charges[r.Charge.Reference] = *r.Charge
			}
			if r.Refund != nil {
				s.addRefund(*r.Refund)
			}
		}
		err := scanner.Err()
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("payment store %s: %v", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	for ref, c := range s.charges {
		if now.Sub(c.At) > retention {
			delete(s.charges, ref)
			delete(s.refunded, ref)
			for k, r := range s.refunds {
				if r.Reference == ref {
					delete(s.refunds, k)
				}
			}
		}
	}
	// Rewrite compacted, then swap it in, so a crash leaves either the old file or the new one.
	tmp := path + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	for _, c := range s.charges {
		c := c
		if err := enc.Encode(record{Charge: &c}); err != nil {
			out.Close()
			return nil, err
		}
	}
	for _, r := range s.refunds {
		r := r
		if err := enc.Encode(record{Refund: &r}); err != nil {
			out.Close()
			return nil, err
		}
	}
	if err := w.Flush(); err != nil {
		out.Close()
		return nil, err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return nil, err
	}
	out.Close()
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		dir.Sync()
		dir.Close()
	}
	s.file, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// append writes r durably; callers hold s.mu.
func (s *Store) append(r record) error {
	if s.file == nil {
		return nil
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		return err
	}
	return s.file.Sync()
}

// Close closes the log file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	return s.file.Close()
}

// refundedFor is how much of the charge named reference has been refunded so far (all its refunds). Callers hold mu.
func (s *Store) refundedFor(reference string) Money {
	return s.refunded[reference]
}

// addRefund records a refund (once per key: replacing one with the same key keeps the total right). Callers hold
// mu, or own the store (while it is opened).
func (s *Store) addRefund(r Refund) {
	key := refundKey(r.Reference, r.Key)
	if previous, ok := s.refunds[key]; ok {
		s.refunded[previous.Reference] -= previous.Amount
	}
	s.refunds[key] = r
	s.refunded[r.Reference] += r.Amount
}
