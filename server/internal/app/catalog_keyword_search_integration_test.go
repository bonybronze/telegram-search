package app

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"
)

func newCatalogKeywordSearchFixture(t *testing.T) *App {
	t.Helper()
	database := installerDatabaseFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	server, err := installDB(ctx, database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if _, err := server.ExecContext(ctx, "CREATE DATABASE `"+database.Name+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	db, err := installDB(ctx, database, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	app := &App{DB: db, Root: "../../.."}
	if err := app.migrate(ctx, false); err != nil {
		t.Fatal(err)
	}
	return app
}

func seedCatalogKeywordResource(t *testing.T, app *App, fields Row, indexed bool) int64 {
	t.Helper()
	link := "https://t.me/keyword_fixture_" + randomHex(6)
	data := catalogMerge(Row{
		"description": "", "type": "channel", "status": "published",
		"url": link, "url_hash": hash(link), "created_at": now(), "updated_at": now(),
	}, fields)
	var id int64
	_, err := app.catalogTransaction(func(tx *sql.Tx) (Row, error) {
		var err error
		id, err = catalogInsert(tx, "resources", data)
		if err != nil || !indexed {
			return nil, err
		}
		return nil, updateResourceSearchTerms(tx, id, data, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func searchCatalogKeywords(t *testing.T, app *App, input Row) Row {
	t.Helper()
	result, err := app.Search(input, "web")
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func catalogKeywordResultIDs(result Row) []int64 {
	items := rowsOf(result["items"])
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		ids = append(ids, integer(item["id"]))
	}
	return ids
}

func assertCatalogKeywordResultIDs(t *testing.T, result Row, want ...int64) {
	t.Helper()
	if got := catalogKeywordResultIDs(result); !slices.Equal(got, want) {
		t.Fatalf("search result IDs = %v, want %v", got, want)
	}
}

func TestCatalogKeywordSearchMySQL(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)

	t.Run("ranks titles first and preserves page slots", func(t *testing.T) {
		alias := seedCatalogKeywordResource(t, app, Row{"title": "HK Hong Kong 目录"}, true)
		description := seedCatalogKeywordResource(t, app, Row{"title": "资源资料", "description": "香港目录"}, true)
		literal := seedCatalogKeywordResource(t, app, Row{"title": "香港最新收录", "type": "group"}, true)
		exact := seedCatalogKeywordResource(t, app, Row{"title": "香港"}, true)
		seedCatalogKeywordResource(t, app, Row{"title": "香港", "type": "group", "status": "hidden"}, true)

		query := Row{"q": "香港", "page_size": 2}
		first := searchCatalogKeywords(t, app, query)
		assertCatalogKeywordResultIDs(t, first, exact, literal)
		if integer(first["total"]) != 4 || integer(first["total_pages"]) != 2 || !boolean(first["has_more"]) {
			t.Fatalf("search did not count four distinct published resources: %#v", first)
		}

		pageTwo := catalogMerge(query, Row{"page": 2, "search_token": first["search_token"]})
		second := searchCatalogKeywords(t, app, pageTwo)
		secondIDs := catalogKeywordResultIDs(second)
		secondSet := slices.Clone(secondIDs)
		slices.Sort(secondSet)
		if !slices.Equal(secondSet, []int64{alias, description}) || boolean(second["has_more"]) || second["search_token"] != first["search_token"] {
			t.Fatalf("second page did not use the existing snapshot: %#v", second)
		}
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, pageTwo), secondIDs...)
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, Row{"q": "香港", "type": "group"}), literal)

		if _, err := app.DB.Exec("UPDATE ts_resources SET status='hidden' WHERE id=?", exact); err != nil {
			t.Fatal(err)
		}
		firstAfterModeration := searchCatalogKeywords(t, app, catalogMerge(query, Row{"search_token": first["search_token"]}))
		assertCatalogKeywordResultIDs(t, firstAfterModeration, literal)
		if position := integer(rowsOf(firstAfterModeration["items"])[0]["snapshot_position"]); position != 2 {
			t.Fatalf("remaining resource moved to snapshot position %d, want 2", position)
		}
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, pageTwo), secondIDs...)
	})

	t.Run("combines concepts and matches aliases across fields", func(t *testing.T) {
		seedCatalogKeywordResource(t, app, Row{"title": "虚拟专用服务器"}, true)
		alias := seedCatalogKeywordResource(t, app, Row{"title": "Hong Kong 入门", "tags": "虚拟专用服务器"}, true)
		exact := seedCatalogKeywordResource(t, app, Row{"title": "香港 VPS"}, true)

		result := searchCatalogKeywords(t, app, Row{"q": "香港 VPS"})
		assertCatalogKeywordResultIDs(t, result, exact, alias)
		if integer(result["total"]) != 2 {
			t.Fatalf("both concepts must match exactly once per resource: %#v", result)
		}
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, Row{"q": "香港VPS"}), exact, alias)
	})

	t.Run("falls back to literal infix when the index has no match", func(t *testing.T) {
		id := seedCatalogKeywordResource(t, app, Row{"title": "Microsoft 中文社区"}, true)
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, Row{"q": "crosoft"}), id)
	})

	t.Run("backfills legacy rows while preserving open snapshots", func(t *testing.T) {
		alias := seedCatalogKeywordResource(t, app, Row{"title": "Japan 内容分发网络"}, false)
		literal := seedCatalogKeywordResource(t, app, Row{"title": "日本 CDN"}, false)
		query := Row{"q": "日本 CDN"}

		before := searchCatalogKeywords(t, app, query)
		assertCatalogKeywordResultIDs(t, before, literal)
		if integer(before["total"]) != 1 {
			t.Fatalf("unindexed literal fallback returned an unexpected total: %#v", before)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if scanned, err := app.backfillResourceSearchBatch(ctx); err != nil || scanned < 2 {
			t.Fatalf("resource backfill scanned %d rows, error = %v", scanned, err)
		}
		if scanned, err := app.backfillResourceSearchBatch(ctx); err != nil || scanned != 0 {
			t.Fatalf("completed backfill scanned %d rows, error = %v", scanned, err)
		}

		after := searchCatalogKeywords(t, app, query)
		assertCatalogKeywordResultIDs(t, after, literal, alias)
		if integer(after["total"]) != 2 {
			t.Fatalf("backfill returned an unexpected total: %#v", after)
		}
		assertCatalogKeywordResultIDs(t, searchCatalogKeywords(t, app, catalogMerge(query, Row{"search_token": before["search_token"]})), literal)
	})
}

func TestCatalogCompositeKeywordSearchBroadensCategory(t *testing.T) {
	app := newCatalogKeywordSearchFixture(t)
	generic := seedCatalogKeywordResource(t, app, Row{"title": "服务器资源交流群"}, true)
	full := seedCatalogKeywordResource(t, app, Row{"title": "香港服务器交流"}, true)
	subtype := seedCatalogKeywordResource(t, app, Row{"title": "独立服务器"}, true)
	locationOnly := seedCatalogKeywordResource(t, app, Row{"title": "香港网络交流"}, true)
	seedCatalogKeywordResource(t, app, Row{"title": "HK CDN"}, true)

	first := searchCatalogKeywords(t, app, Row{"q": "香港服务器", "page_size": 1})
	assertCatalogKeywordResultIDs(t, first, full)
	if integer(first["total"]) != 3 || !boolean(first["has_more"]) {
		t.Fatalf("composite query should include full and category-only matches, not location-only matches: %#v", first)
	}

	paged := catalogMerge(Row{"q": "香港服务器", "page_size": 1}, Row{"search_token": first["search_token"]})
	remaining := []int64{}
	firstIDs := catalogKeywordResultIDs(first)
	for page := int64(2); page <= 3; page++ {
		result := searchCatalogKeywords(t, app, catalogMerge(paged, Row{"page": page}))
		remaining = append(remaining, catalogKeywordResultIDs(result)...)
	}
	slices.Sort(remaining)
	wantRemaining := []int64{generic, subtype}
	slices.Sort(wantRemaining)
	if !slices.Equal(remaining, wantRemaining) {
		t.Fatalf("composite category fallback pages = %v, want %v", remaining, wantRemaining)
	}
	if slices.Contains(remaining, locationOnly) || slices.Contains(firstIDs, locationOnly) {
		t.Fatalf("location-only resource %d should not match the server fallback", locationOnly)
	}

	unsafe := seedCatalogKeywordResource(t, app, Row{"title": "香港安全 CDN"}, true)
	plainCDN := seedCatalogKeywordResource(t, app, Row{"title": "香港 CDN"}, true)
	result := searchCatalogKeywords(t, app, Row{"q": "香港安全CDN", "page_size": 10})
	assertCatalogKeywordResultIDs(t, result, unsafe)
	if integer(result["total"]) != 1 || slices.Contains(catalogKeywordResultIDs(result), plainCDN) {
		t.Fatalf("unknown qualifier was incorrectly broadened: %#v", result)
	}
}
