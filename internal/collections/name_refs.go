package collections

import (
	"context"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// NameRef names a title by what a file name says: its kind ("movie" or
// "show"), title and, when known, year.
type NameRef struct {
	Type  string
	Title string
	Year  int
}

// ResolveNames resolves each name to a catalogue title key, in order (zero
// for a name that matches nothing), through the same exact title-and-year
// lookup, cache and remote budget as list sources. Pending reports names
// left for the next run because the remote lookup budget ran out. Titles
// holds the matched titles, read and hydrated once each.
func (s *Service) ResolveNames(ctx context.Context, refs []NameRef) (keys []core.RatingKey, titles []core.Title, pending int) {
	var mu sync.Mutex
	budget := maxRemoteLookupsPerRun
	allowRemote := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if budget <= 0 {
			return false
		}
		budget--
		return true
	}
	keys = make([]core.RatingKey, len(refs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, r := range refs {
		if r.Title == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			key, deferred := s.resolveRef(ctx, "putio", extRef{Type: r.Type, Title: r.Title, Year: r.Year}, func() bool { return false }, allowRemote, nil)
			mu.Lock()
			defer mu.Unlock()
			keys[i] = key
			if key == 0 && deferred {
				pending++
			}
		}()
	}
	wg.Wait()
	var unique []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, k := range keys {
		if k != 0 && !seen[k] {
			seen[k] = true
			unique = append(unique, k)
		}
	}
	titles, _ = s.titlesForBounded(ctx, unique, allowRemote)
	return keys, titles, pending
}
