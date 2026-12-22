package coord

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	// ColRunRatings holds what people said about runs, one record per run key. It is
	// created with the first rating, and nothing prunes it: a rating is kept when the
	// traces of its run are gone.
	ColRunRatings = "run_ratings"

	RunRatingGood = "good"
	RunRatingBad  = "bad"

	MaxRunLabels     = 10
	MaxRunLabelRunes = 40
	MaxRunNoteRunes  = 2000
	maxRunKeyBytes   = 400
)

// ErrInvalidRunRating is returned for a rating that cannot be stored as it is.
var ErrInvalidRunRating = errors.New("invalid rating")

// RunRating is what a person said about one run. Each part is optional.
type RunRating struct {
	Key       string   `json:"key"`
	Rating    string   `json:"rating,omitempty"` // good | bad
	Labels    []string `json:"labels,omitempty"`
	Note      string   `json:"note,omitempty"`
	UpdatedAt int64    `json:"updated_at"`
}

func (r *RunRating) empty() bool { return r.Rating == "" && len(r.Labels) == 0 && r.Note == "" }

func (r *RunRating) clean() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrInvalidRunRating}, args...)...)
	}
	r.Key = strings.TrimSpace(r.Key)
	if r.Key == "" || len(r.Key) > maxRunKeyBytes {
		return invalid("key must have 1 to %d bytes", maxRunKeyBytes)
	}
	r.Rating = strings.ToLower(strings.TrimSpace(r.Rating))
	if r.Rating != "" && r.Rating != RunRatingGood && r.Rating != RunRatingBad {
		return invalid("rating must be good, bad or empty")
	}
	var labels []string
	seen := make(map[string]bool, len(r.Labels))
	for _, label := range r.Labels {
		label = strings.TrimSpace(label)
		if label == "" || seen[strings.ToLower(label)] {
			continue
		}
		if utf8.RuneCountInString(label) > MaxRunLabelRunes {
			return invalid("a label can have at most %d characters", MaxRunLabelRunes)
		}
		seen[strings.ToLower(label)] = true
		labels = append(labels, label)
	}
	if len(labels) > MaxRunLabels {
		return invalid("a run can have at most %d labels", MaxRunLabels)
	}
	r.Labels = labels
	r.Note = strings.TrimSpace(r.Note)
	if utf8.RuneCountInString(r.Note) > MaxRunNoteRunes {
		return invalid("a note can have at most %d characters", MaxRunNoteRunes)
	}
	if err := memory.ScanSecrets(append([]string{r.Note}, r.Labels...)...); err != nil {
		return invalid("%v", err)
	}
	return nil
}

// SaveRunRating replaces the rating of a run and returns what is stored. One with
// nothing in it is removed. With keepText the labels and the note stay as they are,
// for a caller who cannot see them.
func (s *Service) SaveRunRating(in RunRating, keepText bool) (RunRating, error) {
	if s == nil {
		return RunRating{}, errors.New("coord: service not initialized")
	}
	defer s.beginMutation()()
	if s.readOnly {
		return RunRating{}, errors.New("coord: store is read-only")
	}
	if err := in.clean(); err != nil {
		return RunRating{}, err
	}
	key := []byte(in.Key)
	err := func() error {
		defer s.lockWrite()()
		if s.closed {
			return errors.New("coord: service closed")
		}
		if keepText {
			old, err := s.runRatingLocked(key)
			if err != nil {
				return err
			}
			in.Labels, in.Note = old.Labels, old.Note
		}
		if in.empty() {
			if s.ratingCol == nil {
				return nil
			}
			_, err := s.deleteDoc(s.ratingCol, key)
			return err
		}
		in.UpdatedAt = s.now().Unix()
		if err := s.createRunRatingsLocked(); err != nil {
			return err
		}
		raw, err := jsoncodec.Marshal(in)
		if err != nil {
			return err
		}
		return s.putDoc(s.ratingCol, key, raw)
	}()
	if err != nil {
		return RunRating{}, fmt.Errorf("coord: save rating: %w", err)
	}
	return in, s.flushUnlocked()
}

// RunRatings returns the ratings of the runs that want accepts, by run key.
func (s *Service) RunRatings(want func(key string) bool) (map[string]RunRating, error) {
	if s == nil {
		return nil, errors.New("coord: service not initialized")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("coord: service closed")
	}
	if s.ratingCol == nil {
		return nil, nil
	}
	out := make(map[string]RunRating)
	err := forEachDoc(s.ratingCol, func(id, doc []byte) error {
		if !want(string(id)) {
			return nil
		}
		var rec RunRating
		if err := decodeRunRating(doc, &rec); err != nil {
			return err
		}
		out[string(id)] = rec
		return nil
	})
	return out, err
}

func (s *Service) runRatingLocked(key []byte) (rec RunRating, err error) {
	if s.ratingCol == nil {
		return rec, nil
	}
	raw, err := doccodec.GetJSON(s.ratingCol, key)
	if err != nil || len(raw) == 0 {
		return rec, err
	}
	return rec, decodeRunRating(raw, &rec)
}

// openRunRatings opens the collection if a rating was ever saved.
func (s *Service) openRunRatings() error {
	col, err := s.manager.OpenCollection(ColRunRatings)
	if errors.Is(err, collections.ErrCollectionNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("coord: open collection %q: %w", ColRunRatings, err)
	}
	s.ratingCol = col
	return nil
}

func (s *Service) createRunRatingsLocked() error {
	for attempt := 0; s.ratingCol == nil; attempt++ {
		_, err := s.manager.CreateCollection(&collections.CollectionMeta{
			Name: ColRunRatings,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
		})
		if openErr := s.openRunRatings(); openErr != nil {
			return openErr
		}
		if s.ratingCol != nil {
			return nil
		}
		if attempt >= 15 || !isRetriableRootPublishErr(err) {
			return fmt.Errorf("create collection %q: %w", ColRunRatings, err)
		}
		time.Sleep(retryBackoff(attempt))
	}
	return nil
}

func decodeRunRating(data []byte, out *RunRating) error {
	*out = RunRating{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "key":
			out.Key, err = jsoncodec.String(val, dt, &scratch)
		case "rating":
			out.Rating, err = jsoncodec.String(val, dt, &scratch)
		case "labels":
			out.Labels, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "note":
			out.Note, err = jsoncodec.String(val, dt, &scratch)
		case "updated_at":
			out.UpdatedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}
