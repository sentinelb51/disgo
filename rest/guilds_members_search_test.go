package rest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/disgoorg/disgo/discord"
)

// The request is the one Discord accepted from a bot, and the response a real one with its IDs, names and invite code
// replaced; the first answer is the 202 Discord gives a guild not yet indexed
func TestSearchGuildMembers(t *testing.T) {
	response, err := os.ReadFile(filepath.Join("testdata", "members_search.json"))
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		requests int
		bodies   []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests++
		first := requests == 1
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if first {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"message": "Index not yet available. Try again later", "code": 110000, "documents_indexed": 0, "retry_after": 0}`))
			return
		}
		_, _ = w.Write(response)
	}))
	defer server.Close()

	client := NewClient("token", WithURL(server.URL), WithHTTPClient(server.Client()))
	guilds := NewGuilds(client)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	guildID := snowflake.ID(900000000000000001)
	result, err := guilds.SearchGuildMembers(ctx, guildID, discord.GuildMembersSearch{
		Limit:    1,
		AndQuery: discord.MemberSearchFilter{JoinSourceType: &discord.SearchQuery[discord.JoinSourceType]{Or: []discord.JoinSourceType{discord.JoinSourceTypeInvite}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	want := "POST /guilds/900000000000000001/members-search "
	if len(bodies) != 2 {
		t.Fatalf("%d requests, want the 202 retried once: %q", len(bodies), bodies)
	}
	for _, body := range bodies {
		if len(body) < len(want) || body[:len(want)] != want || !sameJSON(t, body[len(want):], `{"limit":1,"and_query":{"join_source_type":{"or_query":[5]}}}`) {
			t.Errorf("request %q, want %s with the body Discord accepted", body, want)
		}
	}

	if result.GuildID != guildID || result.PageResultCount != 3 || result.TotalResultCount != 3 || len(result.Members) != 3 {
		t.Fatalf("result: guild %d, counts %d/%d, %d members", result.GuildID, result.PageResultCount, result.TotalResultCount, len(result.Members))
	}

	invited := result.Members[0]
	if invited.Member.User.ID != 900000000000000011 || invited.Member.GuildID != guildID || invited.JoinSourceType != discord.JoinSourceTypeInvite ||
		invited.SourceInviteCode == nil || *invited.SourceInviteCode != "q7Rk2Lm9x" || invited.InviterID == nil || *invited.InviterID != 900000000000000013 {
		t.Errorf("invited member: %+v", invited)
	}
	joinedAt := time.Date(2026, 11, 2, 18, 4, 11, 523000000, time.UTC)
	if cursor := invited.Cursor(); cursor.UserID != 900000000000000011 || cursor.GuildJoinedAt != joinedAt.UnixMilli() {
		t.Errorf("cursor: %+v, want the user and %d", cursor, joinedAt.UnixMilli())
	}

	added := result.Members[1]
	if !added.Member.User.Bot || added.JoinSourceType != discord.JoinSourceTypeUnspecified || added.SourceInviteCode != nil || added.InviterID != nil || len(added.Member.RoleIDs) != 1 {
		t.Errorf("bot member: %+v", added)
	}
}

func sameJSON(t *testing.T, got, want string) bool {
	t.Helper()

	var gotValue, wantValue any
	if err := json.Unmarshal([]byte(got), &gotValue); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(gotValue)
	wantJSON, _ := json.Marshal(wantValue)
	return string(gotJSON) == string(wantJSON)
}
