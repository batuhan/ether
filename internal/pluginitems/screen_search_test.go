package pluginitems

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestTitleSearchAcrossContainersAtOneLevel(t *testing.T) {
	ctx := t.Context()
	svc, _ := openTestService(t, Options{})
	decl := plugins.MediaKindMeta{
		Key: "games",
		Levels: []plugins.KindLevel{
			{Key: "system", Container: true},
			{Key: "game", Launchable: true},
		},
		Browse: plugins.KindBrowseDecl{Search: true},
	}
	const plugin = "org.example.games"
	if _, err := svc.UpsertKind(ctx, plugin, 42, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpsertItems(ctx, plugin, "games", []core.KindItem{
		{ID: "one", Level: "system", Title: "Orbit System One"},
		{ID: "two", Level: "system", Title: "System Two"},
		{ID: "orbit-one", Level: "game", ParentID: "one", Title: "Orbit Racer"},
		{ID: "orbit-two", Level: "game", ParentID: "two", Title: "Orbit Rescue"},
		{ID: "other", Level: "game", ParentID: "two", Title: "Castle Runner"},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := svc.Search(ctx, SearchQuery{LibraryID: 42, Level: "game", Query: "ORBI", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range page.Items {
		ids = append(ids, item.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"orbit-one", "orbit-two"}) {
		t.Fatalf("game results = %v, want one matching title from each system", ids)
	}
}
