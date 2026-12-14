// Package notifier_test — service-level tests for amendment handling (N2),
// retract handling (N3), and the isNew numeric-compare fix (issue #236).
//
// These tests exercise the poll loop through stub implementations of the
// Telegram bot and GraphQL client. No network, no S3.
//
// Covered acceptance criteria (issue #128, N2):
//   - Amendment edits the existing Telegram message via the stored tg_message_id;
//     no new message is posted.
//   - The edited message reflects the new content and an incremented rev N.
//   - A changed post with no stored message falls back to a fresh publish.
//   - Pre-N2 posts (zero-value snapshot) are back-filled on first poll without
//     triggering an edit; a subsequent amendment is then detected and edited.
//
// Covered acceptance criteria (issue #129, N3):
//   - A retracted post (detected via postById) edits the existing Telegram
//     message to RETRACTED state.
//   - The message is never deleted (no DeleteMessage call).
//   - A retracted post with no stored message_id is a no-op (postById returns
//     removed=true, but the post is not in the store — nothing to edit).
//   - Retract is idempotent: repeated polls on an already-retracted post do not
//     trigger additional edits.
//   - The retract edit sends an explicitly empty keyboard (not nil) to clear any
//     legacy keyboard — passing nil would leave an existing keyboard intact.
//
// Covered acceptance criteria (issue #236, isNew numeric compare):
//   - isNew returns true for post #10 when last-seen is post #9 (single→double
//     digit boundary — the broken case with lexicographic compare).
//   - isNew returns false for post #9 when last-seen is post #10.
//   - Multi-digit ordering is correct across -9 / -10 / -11 / -100.
//   - Non-numeric / malformed id portions fall back to string compare without
//     panicking.
//   - Per-chain isolation is preserved (last-seen is per chain slug).
package notifier_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ThatsRekt/thatsRekt/notifier/internal/graphql"
	"github.com/ThatsRekt/thatsRekt/notifier/internal/notifier"
	"github.com/ThatsRekt/thatsRekt/notifier/internal/store"
	"github.com/ThatsRekt/thatsRekt/notifier/internal/telegram"
)

// ---- stubs ---------------------------------------------------------------

// stubGQL implements notifier.GQLClient. It serves a fixed slice of posts via
// LatestPosts and a configurable postById response via PostById.
type stubGQL struct {
	mu    sync.Mutex
	posts []graphql.Post

	// postByIdFn, when non-nil, is called by PostById. If nil, PostById
	// returns (nil, nil) (post not found / not retracted).
	postByIdFn func(chainSlug, onchainID string) (*graphql.PostByIdResult, error)
}

func (g *stubGQL) LatestPosts(_ context.Context, _ int) ([]graphql.Post, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]graphql.Post, len(g.posts))
	copy(out, g.posts)
	return out, nil
}

func (g *stubGQL) PostById(_ context.Context, chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
	g.mu.Lock()
	fn := g.postByIdFn
	g.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(chainSlug, onchainID)
}

// stubBot implements notifier.TelegramBot. It records sends, edits, and
// keyboard arguments passed to EditMessageText so tests can assert the
// keyboard-removal behaviour of retractEdit.
//
// editMessageErr, when non-nil, is returned by EditMessageText instead of nil.
// Use this to simulate terminal or transient Telegram API failures in tests.
//
// sendMessageFn, when non-nil, is called by SendMessage and its return values
// override the default (nextID, nil). The function receives chatID, text, and
// parseMode so tests can sequence different responses (e.g. parse error on
// the first HTML call, success on the plain-text fallback). The sends slice is
// always populated regardless of the function's return value.
type stubBot struct {
	mu             sync.Mutex
	sends          []sendCall
	edits          []editCall
	deletes        int
	nextID         int64
	editMessageErr error // returned by EditMessageText when non-nil
	// sendMessageFn is called by SendMessage when non-nil.
	sendMessageFn func(chatID, text, parseMode string) (int64, error)
}

type sendCall struct {
	chatID    string
	text      string
	parseMode string
}

type editCall struct {
	chatID    string
	messageID int64
	text      string
	keyboard  *telegram.InlineKeyboardMarkup // nil means omitted; non-nil means sent
}

func (b *stubBot) SendMessage(_ context.Context, chatID, text, parseMode string, _ *telegram.InlineKeyboardMarkup) (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sends = append(b.sends, sendCall{chatID: chatID, text: text, parseMode: parseMode})
	if b.sendMessageFn != nil {
		return b.sendMessageFn(chatID, text, parseMode)
	}
	b.nextID++
	return b.nextID, nil
}

func (b *stubBot) EditMessageText(_ context.Context, chatID string, messageID int64, text string, kb *telegram.InlineKeyboardMarkup) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.edits = append(b.edits, editCall{chatID: chatID, messageID: messageID, text: text, keyboard: kb})
	return b.editMessageErr
}

// ---- helpers ---------------------------------------------------------------

func makeTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// basePost returns a published post already in the store.
func basePost() graphql.Post {
	return graphql.Post{
		ID:                 "base-1",
		Chain:              graphql.Chain{ChainID: 8453, Slug: "base", Name: "Base"},
		Poster:             "0xaaaa",
		Title:              "Butter Bridge Hack",
		Note:               "summary: Butter Bridge drained\nchains: base\ntxs: 0xaaaa\nsources: @rekt",
		ActionCount:        1,
		LastUpdatedAt:      "2026-05-21T10:00:00Z",
		CreatedAtTimestamp: "2026-05-21T10:00:00Z",
		Attackers:          []string{"0x1111111111111111111111111111111111111111"},
	}
}

// amendedPost returns the same post with a bumped action count and timestamp.
func amendedPost() graphql.Post {
	p := basePost()
	p.ActionCount = 2
	p.LastUpdatedAt = "2026-05-21T11:00:00Z"
	p.Note = "summary: Butter Bridge drained (updated)\nchains: base\ntxs: 0xaaaa\nsources: @rekt"
	return p
}

// populatedStore returns an in-memory store that already knows about base-1.
// The store is initialised directly (not via S3) so tests need no AWS.
func populatedStore(postID string, msgID int64, p graphql.Post) *store.Store {
	st := store.NewInMemory()
	st.RegisterPost(postID, msgID, p.Chain.Slug)
	st.SetLastSeen(p.Chain.Slug, postID)
	st.UpdatePostSnapshot(postID, p.ActionCount, p.LastUpdatedAt)
	return st
}

// ---- N2 tests -----------------------------------------------------------------

// TestPollOnce_AmendmentEditsExistingMessage is the primary acceptance
// criterion: an amended post (changed ActionCount/LastUpdatedAt) that is
// already in the store is edited in place — no new message is posted.
func TestPollOnce_AmendmentEditsExistingMessage(t *testing.T) {
	// Arrange: the store already has base-1 with rev 1 at message_id 42.
	pub := basePost()
	st := populatedStore("base-1", 42, pub)

	// The poll returns the amended version of the same post.
	bot := &stubBot{}
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	// Assert: exactly one edit, zero sends.
	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	bot.mu.Unlock()

	if sends != 0 {
		t.Errorf("expected 0 sends for amendment, got %d", sends)
	}
	if edits != 1 {
		t.Errorf("expected 1 edit for amendment, got %d", edits)
	}

	// The edit must target the correct message id.
	bot.mu.Lock()
	gotMsgID := bot.edits[0].messageID
	bot.mu.Unlock()
	if gotMsgID != 42 {
		t.Errorf("expected edit on message_id=42, got %d", gotMsgID)
	}
}

// TestPollOnce_AmendmentReflectsNewRevision verifies that the edited message
// body shows the bumped rev N derived from the new ActionCount.
func TestPollOnce_AmendmentReflectsNewRevision(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 7, pub)

	bot := &stubBot{}
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits := bot.edits
	bot.mu.Unlock()

	if len(edits) != 1 {
		t.Fatalf("expected 1 edit, got %d", len(edits))
	}

	editedText := edits[0].text
	if !strings.Contains(editedText, "rev 2") {
		t.Errorf("expected edited message to contain 'rev 2', got:\n%s", editedText)
	}
}

// TestPollOnce_UnmappedAmendedPostFallsBackToSend covers the case where a
// not-new post (id ≤ high-water mark) has been amended but the notifier has
// no stored message_id for it (e.g. the post was created before the notifier
// started, then amended later). It must fall back to a fresh publish.
//
// Arrangement:
//   - The store knows about a DIFFERENT post (other-1) so the high-water mark
//     for the chain is set above base-1's on-chain id equivalent, meaning
//     base-1 is not new.
//   - base-1 is absent from the Posts map — the notifier never published it.
//   - The poll returns an amended version of base-1 (ActionCount=2).
//
// Expected: 1 fresh send, 0 edits (fallback to publish).
func TestPollOnce_UnmappedAmendedPostFallsBackToSend(t *testing.T) {
	st := store.NewInMemory()
	// Set the high-water mark to a post id with a higher on-chain number than
	// base-1 ("base-1" has on-chain part "1"; "base-2" has "2" > "1"), so that
	// base-1 is NOT new when polled.
	st.SetLastSeen("base", "base-2")
	// base-1 is intentionally absent from the Posts map.

	bot := &stubBot{}
	// Serve an "amended" base-1 (ActionCount=2) — not new, not in the map.
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	bot.mu.Unlock()

	if sends != 1 {
		t.Errorf("expected 1 fresh send for unmapped amended post, got %d", sends)
	}
	if edits != 0 {
		t.Errorf("expected 0 edits for unmapped post, got %d", edits)
	}
}

// TestPollOnce_UnchangedPostIsNotReprocessed ensures that a post the notifier
// already published, with the same ActionCount and LastUpdatedAt, is not
// re-sent or re-edited (it is neither new nor changed).
func TestPollOnce_UnchangedPostIsNotReprocessed(t *testing.T) {
	pub := basePost()
	// Store already has the post, same snapshot.
	st := populatedStore("base-1", 99, pub)

	bot := &stubBot{}
	// Return the exact same post — no change.
	gql := &stubGQL{posts: []graphql.Post{pub}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	bot.mu.Unlock()

	if sends != 0 {
		t.Errorf("expected 0 sends for unchanged post, got %d", sends)
	}
	if edits != 0 {
		t.Errorf("expected 0 edits for unchanged post, got %d", edits)
	}
}

// TestPollOnce_PreN2BackfillThenDetect verifies the pre-N2 back-fill path:
//
//   - Poll 1: base-1 is in the Posts map but with a zero-value snapshot
//     (LastActionCount==0, LastUpdatedAt==""), simulating a post that existed
//     before N2 deployed. The snapshot must be back-filled to the current
//     on-chain values; no Telegram edit must be issued.
//   - Poll 2: the same post returns with a changed ActionCount/LastUpdatedAt
//     (an on-chain amendment). This time the snapshot exists and differs →
//     the existing Telegram message must be edited in place.
func TestPollOnce_PreN2BackfillThenDetect(t *testing.T) {
	// Arrange: base-1 is mapped (has a tg_message_id) but has a zero-value
	// snapshot — exactly what every N1 post looks like right after N2 deploys.
	st := store.NewInMemory()
	st.RegisterPost("base-1", 42, "base")
	st.SetLastSeen("base", "base-1")
	// Deliberately NOT calling UpdatePostSnapshot — snapshot stays {0, ""}.

	bot := &stubBot{}
	// Poll 1 returns base-1 with ActionCount=1 (unchanged on-chain).
	p1 := basePost() // ActionCount=1
	gql := &stubGQL{posts: []graphql.Post{p1}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// --- Poll 1: back-fill, no edit ---
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends1 := len(bot.sends)
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	if sends1 != 0 {
		t.Errorf("poll 1: expected 0 sends (back-fill only), got %d", sends1)
	}
	if edits1 != 0 {
		t.Errorf("poll 1: expected 0 edits (back-fill only), got %d", edits1)
	}

	// --- Poll 2: amended post → edit in place ---
	gql.mu.Lock()
	gql.posts = []graphql.Post{amendedPost()} // ActionCount=2, new LastUpdatedAt
	gql.mu.Unlock()

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends2 := len(bot.sends)
	edits2 := len(bot.edits)
	var editedMsgID int64
	if edits2 > 0 {
		editedMsgID = bot.edits[0].messageID
	}
	bot.mu.Unlock()

	if sends2 != 0 {
		t.Errorf("poll 2: expected 0 sends (edit in place), got %d", sends2)
	}
	if edits2 != 1 {
		t.Errorf("poll 2: expected 1 edit after amendment, got %d", edits2)
	}
	if editedMsgID != 42 {
		t.Errorf("poll 2: expected edit on message_id=42, got %d", editedMsgID)
	}
}

// TestPollOnce_AmendEditMissingPostStateReturnsError was previously guarding
// against amendEdit silently zeroing vote counts when PostState was absent.
// The vote subsystem has been removed (issue #181); amendEdit no longer reads
// PostState and so this guard clause is no longer needed. Test retained as a
// documented tombstone.
func TestPollOnce_AmendEditMissingPostStateReturnsError(t *testing.T) {
	t.Skip("vote subsystem removed (#181): PostState guard in amendEdit no longer exists")
}

// ---- N3: retract handling tests --------------------------------------------
//
// N3 retract detection uses the per-chain postById query, NOT the unified
// posts feed. The gateway's posts(...) feed permanently excludes retracted
// posts (removed_eq: false filter). The checkRetracts pass in PollOnce calls
// PostById for each stored, non-retracted post to detect the removed flag.
//
// Test strategy: populate the store with a known post, configure stubGQL's
// postByIdFn to return removed=true for that post's (chain, onchainID), then
// call PollOnce and assert that retractEdit fired exactly once on the correct
// message id.

// retractedPostByIdResult returns a PostByIdResult with Removed=true and the
// title from basePost, matching what the real postById query would return.
func retractedPostByIdResult() *graphql.PostByIdResult {
	return &graphql.PostByIdResult{
		Removed: true,
		Title:   "Butter Bridge Hack",
	}
}

// TestPollOnce_RetractEditsMessageToRetractedState is the primary N3 acceptance
// criterion: a retracted post (detected via postById) that is in the store must
// trigger an in-place edit of the existing Telegram message to the RETRACTED
// state, not a new send.
func TestPollOnce_RetractEditsMessageToRetractedState(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 55, pub)

	bot := &stubBot{}
	gql := &stubGQL{
		posts: []graphql.Post{}, // feed is empty — retracted post is absent from feed
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	var editMsgID int64
	var editText string
	if edits > 0 {
		editMsgID = bot.edits[0].messageID
		editText = bot.edits[0].text
	}
	bot.mu.Unlock()

	// No new message — must edit in place.
	if sends != 0 {
		t.Errorf("retract: expected 0 sends, got %d", sends)
	}
	if edits != 1 {
		t.Errorf("retract: expected 1 edit, got %d", edits)
	}
	// Edit must target the stored message id.
	if editMsgID != 55 {
		t.Errorf("retract: expected edit on message_id=55, got %d", editMsgID)
	}
	// The edited text must contain "RETRACTED" with struck-through formatting.
	if !strings.Contains(editText, "RETRACTED") {
		t.Errorf("retract: edited message must contain RETRACTED, got:\n%s", editText)
	}
}

// TestPollOnce_RetractNeverDeletesMessage verifies the auditable-channel
// guarantee: the notifier never calls DeleteMessage for a retracted post.
// The stubBot does not implement DeleteMessage; if the service calls it the
// compiler would catch it (interface mismatch), so this test documents the
// constraint in test form rather than catching a runtime panic.
//
// The real assertion here is: the edit count is 1 (message updated to RETRACTED)
// and the send count is 0 (no new message posted as a "replacement").
func TestPollOnce_RetractNeverDeletesMessage(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 77, pub)

	bot := &stubBot{}
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	deletes := bot.deletes
	sends := len(bot.sends)
	edits := len(bot.edits)
	bot.mu.Unlock()

	// Channel must stay auditable: no deletes.
	if deletes != 0 {
		t.Errorf("retract: message must never be deleted, got %d delete calls", deletes)
	}
	// Edit happened, no fresh send.
	if edits != 1 {
		t.Errorf("retract: expected 1 edit (RETRACTED state), got %d", edits)
	}
	if sends != 0 {
		t.Errorf("retract: expected 0 sends, got %d", sends)
	}
}

// TestPollOnce_RetractUnmappedPostIsNoOp verifies that a retracted post with
// no stored Telegram message_id is a no-op — no edit, no send, no delete.
// postById may return removed=true, but without a stored message_id there is
// nothing to edit; posting a fresh "retracted" message would be channel noise.
func TestPollOnce_RetractUnmappedPostIsNoOp(t *testing.T) {
	// The store knows about a different post ("base-2") so the high-water mark
	// for the chain is above base-1's on-chain id, making base-1 not-new.
	// base-1 is NOT in the Posts map — StoredPosts() will not return it.
	st := store.NewInMemory()
	st.SetLastSeen("base", "base-2")

	bot := &stubBot{}
	gql := &stubGQL{
		posts: []graphql.Post{},
		// Even if postById would return removed=true for base-1, the store
		// doesn't have base-1 in its Posts map, so checkRetracts never calls
		// PostById for it — StoredPosts only returns posts the notifier has
		// already published. No postByIdFn needed.
		postByIdFn: nil,
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	deletes := bot.deletes
	bot.mu.Unlock()

	if sends != 0 {
		t.Errorf("retract unmapped: expected 0 sends, got %d", sends)
	}
	if edits != 0 {
		t.Errorf("retract unmapped: expected 0 edits, got %d", edits)
	}
	if deletes != 0 {
		t.Errorf("retract unmapped: expected 0 deletes, got %d", deletes)
	}
}

// TestPollOnce_RetractIsIdempotent verifies that repeated polls on an already-
// retracted post do not trigger additional edits. The RETRACTED edit happens
// exactly once; subsequent polls on the same post are no-ops because StoredPosts
// excludes already-retracted posts.
func TestPollOnce_RetractIsIdempotent(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 88, pub)

	bot := &stubBot{}
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — retract is applied.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	if edits1 != 1 {
		t.Fatalf("retract idempotency: expected 1 edit on first poll, got %d", edits1)
	}

	// Poll 2 — same post is still retracted. StoredPosts excludes it (Retracted=true).
	// PostById must NOT be called again; no additional edit.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	sends2 := len(bot.sends)
	bot.mu.Unlock()

	if edits2 != 1 {
		t.Errorf("retract idempotency: expected still 1 edit after second poll, got %d", edits2)
	}
	if sends2 != 0 {
		t.Errorf("retract idempotency: expected 0 sends on second poll, got %d", sends2)
	}
}

// TestPollOnce_PreN3BackfillChainSlug verifies that a mapped pre-N3 post whose
// stored ChainSlug is "" (every post published before N3 deployed) gets its
// ChainSlug back-filled from the feed on the next poll, making it visible to
// StoredPosts and therefore to checkRetracts.
//
// Two-poll sequence:
//   - Poll 1: post appears in the feed, is mapped but has ChainSlug=="".
//     PollOnce must write the ChainSlug from p.Chain.Slug to the store.
//     StoredPosts must return the post after this poll.
//   - Poll 2: feed is empty (post retracted, filtered out by gateway); postById
//     returns removed=true. checkRetracts must now detect the retract and edit
//     the message to RETRACTED state.
func TestPollOnce_PreN3BackfillChainSlug(t *testing.T) {
	// Arrange: store has base-1 mapped with NO ChainSlug (pre-N3 state).
	// We use NewInMemory + RegisterPost with an empty slug to simulate
	// a post that was published before N3 deployed.
	st := store.NewInMemory()
	st.RegisterPost("base-1", 55, "") // empty slug — pre-N3 backlog
	st.SetLastSeen("base", "base-1")
	st.UpdatePostSnapshot("base-1", basePost().ActionCount, basePost().LastUpdatedAt)

	// Verify precondition: StoredPosts skips the post because ChainSlug=="".
	if got := st.StoredPosts(); len(got) != 0 {
		t.Fatalf("precondition failed: expected StoredPosts to be empty before back-fill, got %d entries", len(got))
	}

	bot := &stubBot{}
	// Poll 1 feed: post is still live (not yet retracted) — appears in feed.
	gql := &stubGQL{
		posts: []graphql.Post{basePost()},
		// postById not called in poll 1 because StoredPosts is empty pre-back-fill.
		postByIdFn: nil,
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// --- Poll 1: back-fill ChainSlug ---
	svc.PollOnce(context.Background())

	// After poll 1, StoredPosts must include base-1 (ChainSlug was back-filled).
	stored := st.StoredPosts()
	if len(stored) != 1 {
		t.Fatalf("poll 1: expected StoredPosts to have 1 entry after back-fill, got %d", len(stored))
	}
	if stored[0].PostID != "base-1" {
		t.Errorf("poll 1: expected stored post id 'base-1', got %q", stored[0].PostID)
	}
	if stored[0].ChainSlug != "base" {
		t.Errorf("poll 1: expected stored ChainSlug 'base', got %q", stored[0].ChainSlug)
	}

	// No Telegram activity on poll 1 — back-fill is a store-only operation.
	bot.mu.Lock()
	sends1 := len(bot.sends)
	edits1 := len(bot.edits)
	bot.mu.Unlock()
	if sends1 != 0 {
		t.Errorf("poll 1: expected 0 sends (back-fill only), got %d", sends1)
	}
	if edits1 != 0 {
		t.Errorf("poll 1: expected 0 edits (back-fill only), got %d", edits1)
	}

	// --- Poll 2: post retracted — checkRetracts must detect and edit ---
	gql.mu.Lock()
	gql.posts = []graphql.Post{} // post is gone from feed (filtered by gateway)
	gql.postByIdFn = func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
		if chainSlug == "base" && onchainID == "1" {
			return retractedPostByIdResult(), nil
		}
		return nil, nil
	}
	gql.mu.Unlock()

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	var editMsgID int64
	var editText string
	if edits2 > 0 {
		editMsgID = bot.edits[0].messageID
		editText = bot.edits[0].text
	}
	bot.mu.Unlock()

	if edits2 != 1 {
		t.Errorf("poll 2: expected 1 retract edit after back-fill, got %d", edits2)
	}
	if editMsgID != 55 {
		t.Errorf("poll 2: expected edit on message_id=55, got %d", editMsgID)
	}
	if !strings.Contains(editText, "RETRACTED") {
		t.Errorf("poll 2: edited message must contain RETRACTED, got:\n%s", editText)
	}
}

// TestPollOnce_RetractClearsKeyboard verifies that the retract edit explicitly
// sends an empty InlineKeyboardMarkup rather than nil. Passing nil to
// EditMessageText would omit reply_markup from the request body (omitempty),
// causing Telegram to leave any existing keyboard intact on the retracted
// message. An explicitly empty keyboard guarantees the message is button-free
// after retraction — important for any message that still carries a legacy
// keyboard from before the vote subsystem was removed (#181).
func TestPollOnce_RetractClearsKeyboard(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 100, pub)

	bot := &stubBot{}
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits := bot.edits
	bot.mu.Unlock()

	if len(edits) != 1 {
		t.Fatalf("retract keyboard: expected 1 edit, got %d", len(edits))
	}

	kb := edits[0].keyboard
	// keyboard must be non-nil — a nil keyboard (omitempty) would leave any
	// existing keyboard intact on the Telegram message.
	if kb == nil {
		t.Fatalf("retract keyboard: EditMessageText must receive a non-nil keyboard to clear any legacy buttons; got nil")
	}
	// The keyboard must have zero rows — an explicit empty InlineKeyboardMarkup.
	if len(kb.InlineKeyboard) != 0 {
		t.Errorf("retract keyboard: expected 0 keyboard rows (empty), got %d", len(kb.InlineKeyboard))
	}
}

// ---- issue #236: isNew numeric compare tests --------------------------------
//
// These tests are driven through PollOnce because isNew is unexported. The
// load-bearing assertion in each case is the send/edit count: a correct numeric
// compare means post #10 IS new when last-seen is #9 (→ 1 send); a broken lex
// compare means post #10 is NOT new (→ 0 sends, falls into State-5 fallback).
//
// We explicitly check that the send count is 1 AND that SetLastSeen advanced the
// high-water mark, because the fallback path (State 5) would also produce 1 send
// but would NOT advance the high-water mark. That distinction is how we prove
// isNew returned true (State 1) versus the fallback (State 5).

// makeEthPost builds a minimal graphql.Post on the "ethereum" chain with the
// given composite id (e.g. "ethereum-10").
func makeEthPost(id string) graphql.Post {
	return graphql.Post{
		ID:                 id,
		Chain:              graphql.Chain{ChainID: 1, Slug: "ethereum", Name: "Ethereum"},
		Poster:             "0xbbbb",
		Title:              "Test Hack",
		Note:               "summary: test\nchains: ethereum\ntxs: 0x1\nsources: @rekt",
		ActionCount:        1,
		LastUpdatedAt:      "2026-06-01T00:00:00Z",
		CreatedAtTimestamp: "2026-06-01T00:00:00Z",
		Attackers:          []string{"0x2222222222222222222222222222222222222222"},
	}
}

// makeSvc returns a Service configured with an in-memory store pre-seeded with
// the given last-seen id for the "ethereum" chain.
func makeSvc(t *testing.T, lastSeenID string, postToServe graphql.Post) (*notifier.Service, *stubBot, *store.Store) {
	t.Helper()
	st := store.NewInMemory()
	if lastSeenID != "" {
		st.SetLastSeen("ethereum", lastSeenID)
	}
	bot := &stubBot{}
	gql := &stubGQL{posts: []graphql.Post{postToServe}}
	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}
	return svc, bot, st
}

// TestIsNew_SingleToDoubleDigitBoundary_IsNew is the load-bearing regression
// test for issue #236. Post #10 with last-seen #9 MUST be treated as new
// (numeric 10 > 9). With the old lexicographic compare "10" > "9" is false,
// so this test fails against the unfixed code.
func TestIsNew_SingleToDoubleDigitBoundary_IsNew(t *testing.T) {
	post := makeEthPost("ethereum-10")
	svc, bot, st := makeSvc(t, "ethereum-9", post)

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	bot.mu.Unlock()

	// Must have published exactly one new message (State 1, not State 5 fallback).
	if sends != 1 {
		t.Errorf("isNew boundary: expected 1 send for ethereum-10 > ethereum-9, got %d (lex compare bug?)", sends)
	}

	// High-water mark must have advanced to ethereum-10 (State 1 path).
	// State-5 fallback also sends but does NOT call SetLastSeen.
	if got := st.LastSeen("ethereum"); got != "ethereum-10" {
		t.Errorf("isNew boundary: expected lastSeen to advance to ethereum-10, got %q", got)
	}
}

// TestIsNew_SingleToDoubleDigitBoundary_NotNew is the inverse: post #9 with
// last-seen #10 must NOT be treated as new (9 < 10 numerically).
func TestIsNew_SingleToDoubleDigitBoundary_NotNew(t *testing.T) {
	// We need a mapped post for State 3 (not new, mapped, unchanged) so that
	// PollOnce doesn't fall through to the State-5 fallback and send anyway.
	st := store.NewInMemory()
	st.SetLastSeen("ethereum", "ethereum-10")
	post9 := makeEthPost("ethereum-9")
	// Register the post in the store so PollOnce reaches State 3 (skip).
	st.RegisterPost("ethereum-9", 99, "ethereum")
	st.UpdatePostSnapshot("ethereum-9", post9.ActionCount, post9.LastUpdatedAt)

	bot := &stubBot{}
	gql := &stubGQL{posts: []graphql.Post{post9}}
	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	bot.mu.Unlock()

	if sends != 0 {
		t.Errorf("isNew inverse: expected 0 sends for ethereum-9 when last-seen is ethereum-10, got %d", sends)
	}
	if edits != 0 {
		t.Errorf("isNew inverse: expected 0 edits (post is unchanged), got %d", edits)
	}
}

// TestIsNew_MultiDigitOrdering exercises the full single→double→triple digit
// range. Each step: poll a post whose id is one step ahead of last-seen and
// assert it is treated as new. This catches regressions where numeric ordering
// is correct for 9→10 but breaks for 10→11, 11→100, etc.
func TestIsNew_MultiDigitOrdering(t *testing.T) {
	cases := []struct {
		lastSeen string
		postID   string
	}{
		{"ethereum-9", "ethereum-10"},
		{"ethereum-10", "ethereum-11"},
		{"ethereum-11", "ethereum-100"},
		{"ethereum-99", "ethereum-100"},
		{"ethereum-100", "ethereum-101"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.lastSeen+"_to_"+tc.postID, func(t *testing.T) {
			post := makeEthPost(tc.postID)
			svc, bot, st := makeSvc(t, tc.lastSeen, post)

			svc.PollOnce(context.Background())

			bot.mu.Lock()
			sends := len(bot.sends)
			bot.mu.Unlock()

			if sends != 1 {
				t.Errorf("multi-digit: expected 1 send (%s > %s), got %d", tc.postID, tc.lastSeen, sends)
			}
			if got := st.LastSeen("ethereum"); got != tc.postID {
				t.Errorf("multi-digit: expected lastSeen=%s, got %q", tc.postID, got)
			}
		})
	}
}

// TestIsNew_MalformedIDFallbackNoPanic verifies that malformed / non-numeric id
// portions do not panic and fall back gracefully to string compare. A malformed
// id is any id whose trailing part (after the last "-") is not a base-10 int.
func TestIsNew_MalformedIDFallbackNoPanic(t *testing.T) {
	cases := []struct {
		name     string
		lastSeen string
		postID   string
		wantNew  bool
	}{
		// Lexicographic: "z" > "a" → true. Both non-numeric → string fallback.
		{
			name:     "both_non_numeric_greater",
			lastSeen: "ethereum-abc",
			postID:   "ethereum-xyz",
			wantNew:  true,
		},
		// Lexicographic: "a" > "z" → false. Both non-numeric → string fallback.
		{
			name:     "both_non_numeric_lesser",
			lastSeen: "ethereum-xyz",
			postID:   "ethereum-abc",
			wantNew:  false,
		},
		// postID has no "-" separator → onchainPart returns whole id.
		// Both onchainParts are non-numeric: "malformedid" vs "1" (numeric, but
		// postID part is non-numeric). Falls back to string compare. Should not panic.
		// "malformedid" > "1" is true lex ('m' > '1'), so isNew → true → 1 send.
		{
			name:     "no_separator_in_post_id",
			lastSeen: "ethereum-1",
			postID:   "malformedid",
			wantNew:  true, // "malformedid" > "1" lex; primary check is no panic
		},
		// lastSeen has no separator. onchainPart returns the whole id. No panic.
		// "2" > "malformed" is false lex ('2' < 'm'), so isNew → false → 0 sends.
		{
			name:     "no_separator_in_last_seen",
			lastSeen: "malformed",
			postID:   "ethereum-2",
			wantNew:  false, // "2" < "malformed" lex; primary check is no panic
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// For the "not new" cases we need the post in the store to avoid
			// the State-5 fallback sending unconditionally.
			st := store.NewInMemory()
			if tc.lastSeen != "" {
				st.SetLastSeen("ethereum", tc.lastSeen)
			}
			post := makeEthPost(tc.postID)
			if !tc.wantNew {
				// Register the post so State-3 (skip) fires instead of State-5 send.
				st.RegisterPost(tc.postID, 1, "ethereum")
				st.UpdatePostSnapshot(tc.postID, post.ActionCount, post.LastUpdatedAt)
			}

			bot := &stubBot{}
			gql := &stubGQL{posts: []graphql.Post{post}}
			svc := &notifier.Service{
				GQL:       gql,
				Bot:       bot,
				Store:     st,
				ChannelID: "@testchan",
				SiteURL:   "https://thatsrekt.com",
				Logger:    makeTestLogger(),
			}

			// The primary assertion is "does not panic". We also check send
			// count for cases where the expected behaviour is deterministic.
			svc.PollOnce(context.Background())

			bot.mu.Lock()
			sends := len(bot.sends)
			bot.mu.Unlock()

			if tc.wantNew && sends == 0 {
				t.Errorf("malformed fallback %s: expected a send (isNew=true), got 0", tc.name)
			}
			if !tc.wantNew && sends != 0 {
				t.Errorf("malformed fallback %s: expected 0 sends (isNew=false), got %d", tc.name, sends)
			}
		})
	}
}

// TestIsNew_PerChainIsolation verifies that the last-seen high-water mark is
// per chain: ethereum-9 as last-seen for "ethereum" must not affect the
// "base" chain, and vice versa. A post on "base-10" is new regardless of
// what ethereum's last-seen value is.
func TestIsNew_PerChainIsolation(t *testing.T) {
	st := store.NewInMemory()
	// Seed ethereum with a high-water mark of ethereum-100.
	st.SetLastSeen("ethereum", "ethereum-100")
	// base chain has no entry — first post should be treated as new.

	post := graphql.Post{
		ID:                 "base-1",
		Chain:              graphql.Chain{ChainID: 8453, Slug: "base", Name: "Base"},
		Poster:             "0xcccc",
		Title:              "Base Chain Post",
		Note:               "summary: test\nchains: base\ntxs: 0x2\nsources: @rekt",
		ActionCount:        1,
		LastUpdatedAt:      "2026-06-01T00:00:00Z",
		CreatedAtTimestamp: "2026-06-01T00:00:00Z",
		Attackers:          []string{"0x3333333333333333333333333333333333333333"},
	}

	bot := &stubBot{}
	gql := &stubGQL{posts: []graphql.Post{post}}
	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	bot.mu.Unlock()

	// base-1 is new for the base chain (no prior last-seen entry).
	if sends != 1 {
		t.Errorf("per-chain isolation: expected 1 send for base-1 (base chain fresh), got %d", sends)
	}
	// ethereum high-water mark must be unchanged.
	if got := st.LastSeen("ethereum"); got != "ethereum-100" {
		t.Errorf("per-chain isolation: ethereum last-seen should be unchanged, got %q", got)
	}
	// base high-water mark must have advanced to base-1.
	if got := st.LastSeen("base"); got != "base-1" {
		t.Errorf("per-chain isolation: base last-seen should be base-1, got %q", got)
	}
}

// TestIsNew_EmptyLastSeen verifies the unchanged behaviour: when no last-seen
// exists for a chain, every post on that chain is treated as new.
func TestIsNew_EmptyLastSeen(t *testing.T) {
	post := makeEthPost("ethereum-1")
	svc, bot, st := makeSvc(t, "", post)

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	bot.mu.Unlock()

	if sends != 1 {
		t.Errorf("empty last-seen: expected 1 send for first post on fresh chain, got %d", sends)
	}
	if got := st.LastSeen("ethereum"); got != "ethereum-1" {
		t.Errorf("empty last-seen: expected lastSeen=ethereum-1, got %q", got)
	}
}

// ---- issue #256: terminal-edit handling tests --------------------------------
//
// These tests cover the non-terminal edit-retry loop bug (Bug 2 of #256).
//
// When EditMessageText returns a terminal error (ErrTerminalEdit — e.g.
// "message to edit not found"), the service must:
//   - For amendment edits: advance the post snapshot so the edit is not
//     retried on the next poll. The message is lost; there is nothing to
//     retry. Without this fix, state.json is frozen forever.
//   - For retract edits: mark the post retracted so checkRetracts stops
//     probing it. The message is lost; the false-accusation risk is moot.
//
// When EditMessageText returns a transient (non-terminal) error, the service
// must NOT advance the snapshot — retry on next poll is correct.

// terminalEditErr returns a terminal error with MessageGone=true: the message
// was deleted from the channel. For retract paths, MarkRetracted is safe. For
// amendment paths, advancing the snapshot stops the retry loop (cosmetic loss).
func terminalEditErr() error {
	return &telegram.ErrTerminalEdit{
		Description: "Bad Request: message to edit not found",
		MessageGone: true,
	}
}

// uneditableEditErr returns a terminal error with MessageGone=false: the message
// EXISTS and is still publicly visible, but the bot cannot edit it (edit window
// expired or admin rights revoked). For retract paths, MarkRetracted must NOT be
// called — a false accusation is still publicly visible. The correct Telegram API
// string is "message can't be edited" (NOT "can't edit message").
func uneditableEditErr() error {
	return &telegram.ErrTerminalEdit{
		Description: "Bad Request: message can't be edited",
		MessageGone: false,
	}
}

// TestAmendEdit_TerminalErrorAdvancesSnapshot verifies that a terminal edit
// failure on an amendment advances the stored snapshot (tombstones the revision)
// so the retry loop cannot fire again for the same on-chain state.
//
// Two-poll sequence:
//  1. Poll 1: post is amended (ActionCount 1→2). EditMessageText fails terminally.
//     Expected: snapshot advances to {ActionCount:2, LastUpdatedAt: updated}.
//  2. Poll 2: same feed, same post. Snapshot now matches feed → no edit, no send
//     (State 3: unchanged). Proves the loop has terminated.
func TestAmendEdit_TerminalErrorAdvancesSnapshot(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 42, pub)

	bot := &stubBot{editMessageErr: terminalEditErr()}
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — terminal edit failure should advance the snapshot.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits1 := len(bot.edits)
	sends1 := len(bot.sends)
	bot.mu.Unlock()

	if edits1 != 1 {
		t.Errorf("poll 1: expected 1 edit attempt (to record the failure), got %d", edits1)
	}
	if sends1 != 0 {
		t.Errorf("poll 1: expected 0 sends, got %d", sends1)
	}

	// Poll 2 — same feed. If the snapshot was NOT advanced, another edit fires.
	// If it WAS advanced, the post is State 3 (unchanged) → no edit.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	sends2 := len(bot.sends)
	bot.mu.Unlock()

	if edits2 != 1 {
		t.Errorf("poll 2: expected still 1 total edit (no retry after terminal failure), got %d — snapshot was not advanced", edits2)
	}
	if sends2 != 0 {
		t.Errorf("poll 2: expected 0 sends, got %d", sends2)
	}
}

// TestAmendEdit_TransientErrorDoesNotAdvanceSnapshot verifies that a transient
// (non-terminal) edit failure does NOT advance the snapshot — the retry-on-next-
// poll behaviour is correct and must be preserved.
//
// Two-poll sequence:
//  1. Poll 1: post is amended. EditMessageText returns a transient error.
//     Expected: snapshot is NOT advanced (same as before).
//  2. Poll 2: same feed, edit now succeeds.
//     Expected: edit fires again (retry) — proves the transient path retries.
func TestAmendEdit_TransientErrorDoesNotAdvanceSnapshot(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 42, pub)

	transientErr := fmt.Errorf("do editMessageText: connection reset by peer")

	bot := &stubBot{editMessageErr: transientErr}
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — transient failure. Snapshot must NOT advance.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	if edits1 != 1 {
		t.Errorf("poll 1: expected 1 edit attempt, got %d", edits1)
	}

	// Poll 2 — let it succeed now.
	bot.mu.Lock()
	bot.editMessageErr = nil
	bot.mu.Unlock()

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	bot.mu.Unlock()

	if edits2 != 2 {
		t.Errorf("poll 2: expected 2 total edits (retry after transient), got %d — snapshot was incorrectly advanced on transient error", edits2)
	}
}

// TestRetractEdit_TerminalErrorMarksRetracted verifies that a terminal edit
// failure on a retract marks the post retracted in the store, preventing the
// infinite retry loop from firing on subsequent polls.
//
// Two-poll sequence:
//  1. Poll 1: postById returns removed=true. EditMessageText fails terminally
//     ("message to edit not found"). Expected: post is marked retracted.
//  2. Poll 2: same postById. Expected: StoredPosts() excludes the post (already
//     retracted) → PostById is NOT called → no additional edit attempt.
func TestRetractEdit_TerminalErrorMarksRetracted(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 55, pub)

	bot := &stubBot{editMessageErr: terminalEditErr()}
	postByIdCallCount := 0
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			postByIdCallCount++
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — retract edit fails terminally. Post must be marked retracted.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()
	callsAfterPoll1 := postByIdCallCount

	if edits1 != 1 {
		t.Errorf("poll 1: expected 1 edit attempt, got %d", edits1)
	}
	if callsAfterPoll1 != 1 {
		t.Errorf("poll 1: expected 1 postById call, got %d", callsAfterPoll1)
	}

	// Verify the store marks the post retracted.
	if !st.IsRetracted("base-1") {
		t.Errorf("poll 1: post must be marked retracted after terminal edit failure")
	}

	// Poll 2 — post is already retracted → StoredPosts() excludes it → no PostById call.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	bot.mu.Unlock()
	callsAfterPoll2 := postByIdCallCount

	if edits2 != 1 {
		t.Errorf("poll 2: expected still 1 total edit (no retry after terminal), got %d", edits2)
	}
	if callsAfterPoll2 != 1 {
		t.Errorf("poll 2: expected 0 additional postById calls (post is retracted), got %d total", callsAfterPoll2)
	}
}

// ---- B3: MessageGone split tests ---------------------------------------------
//
// These tests cover the two sub-classes of ErrTerminalEdit introduced to fix
// the "isTerminalEditError" landmine (issue #257 review blocker B3).
//
// The split:
//   - MessageGone=true ("message to edit not found"): message is gone, MarkRetracted is safe.
//   - MessageGone=false ("message can't be edited"): message EXISTS, do NOT MarkRetracted.
//     A false accusation is still publicly visible; human intervention is required.

// TestRetractEdit_MessageGone_MarksRetracted verifies that a terminal retract
// edit where the message is gone (MessageGone=true) marks the post retracted and
// stops retrying. This is the safe path — the false-accusation risk is moot
// because there is nothing left in the channel.
//
// Mutation evidence: delete the `if termErr.MessageGone` branch (make it never
// call MarkRetracted) →
//
//	--- FAIL: TestRetractEdit_MessageGone_MarksRetracted
//	    service_test.go:NN: poll 1: post must be marked retracted when message is gone
func TestRetractEdit_MessageGone_MarksRetracted(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 77, pub)

	bot := &stubBot{editMessageErr: terminalEditErr()} // MessageGone=true
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	// Message is gone → MarkRetracted must have been called.
	if !st.IsRetracted("base-1") {
		t.Errorf("poll 1: post must be marked retracted when message is gone (MessageGone=true)")
	}

	// Poll 2: post is retracted → StoredPosts excludes it → no further edits.
	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	bot.mu.Unlock()

	if edits2 != edits1 {
		t.Errorf("poll 2: expected no additional edits after MarkRetracted, got %d total (was %d)", edits2, edits1)
	}
}

// TestRetractEdit_MessageUneditable_NotMarkedRetracted verifies that a terminal
// retract edit where the message EXISTS but cannot be edited (MessageGone=false)
// does NOT call MarkRetracted and keeps retrying on subsequent polls.
//
// This is the dangerous path: the false accusation is still publicly visible.
// The correct behaviour is to keep the retry loop alive (emitting an ERROR log)
// until a human manually retracts the message.
//
// Mutation evidence: change the `if termErr.MessageGone` check to always call
// MarkRetracted →
//
//	--- FAIL: TestRetractEdit_MessageUneditable_NotMarkedRetracted
//	    service_test.go:NN: poll 1: post must NOT be marked retracted when message is still visible (MessageGone=false)
//	    service_test.go:NN: poll 2: expected 2 total edit attempts (retry for uneditable), got 1
func TestRetractEdit_MessageUneditable_NotMarkedRetracted(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 88, pub)

	bot := &stubBot{editMessageErr: uneditableEditErr()} // MessageGone=false
	postByIdCalls := 0
	gql := &stubGQL{
		posts: []graphql.Post{},
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			postByIdCalls++
			if chainSlug == "base" && onchainID == "1" {
				return retractedPostByIdResult(), nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — uneditable retract fail. Must NOT mark retracted.
	svc.PollOnce(context.Background())

	if st.IsRetracted("base-1") {
		t.Errorf("poll 1: post must NOT be marked retracted when message is still visible (MessageGone=false)")
	}
	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	// Poll 2 — post is still in StoredPosts (not retracted) → retry fires.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	bot.mu.Unlock()

	if edits2 != edits1+1 {
		t.Errorf("poll 2: expected %d total edit attempts (retry for uneditable), got %d", edits1+1, edits2)
	}
	if st.IsRetracted("base-1") {
		t.Errorf("poll 2: post must still not be marked retracted after two failed uneditable retract attempts")
	}
	if postByIdCalls != 2 {
		t.Errorf("expected 2 postById calls (one per poll), got %d", postByIdCalls)
	}
}

// TestAmendEdit_MessageUneditable_TombstonesSnapshot verifies that a terminal
// amendment edit where the message is uneditable (MessageGone=false) still
// advances the snapshot. For amendments, both MessageGone=true and =false
// advance the snapshot — the harm is cosmetic (stale content) not a safety issue.
// The retry loop stopping is more important than preserving the latest content.
//
// Mutation evidence: skip UpdatePostSnapshot for MessageGone=false on amendment →
//
//	--- FAIL: TestAmendEdit_MessageUneditable_TombstonesSnapshot
//	    service_test.go:NN: poll 2: expected still 1 total edit (snapshot must advance for uneditable), got 2
func TestAmendEdit_MessageUneditable_TombstonesSnapshot(t *testing.T) {
	pub := basePost()
	st := populatedStore("base-1", 42, pub)

	bot := &stubBot{editMessageErr: uneditableEditErr()} // MessageGone=false
	gql := &stubGQL{posts: []graphql.Post{amendedPost()}}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	// Poll 1 — uneditable amendment. Snapshot must advance despite MessageGone=false.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits1 := len(bot.edits)
	bot.mu.Unlock()

	if edits1 != 1 {
		t.Errorf("poll 1: expected 1 edit attempt, got %d", edits1)
	}

	// Poll 2 — same feed. If snapshot was advanced, post is State 3 (unchanged) → no edit.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	edits2 := len(bot.edits)
	bot.mu.Unlock()

	if edits2 != 1 {
		t.Errorf("poll 2: expected still 1 total edit (snapshot must advance for uneditable), got %d", edits2)
	}
}

// ---- Job2: orphan backfill no-spam proof ------------------------------------
//
// This test is the definitive proof that deploying PR #257 + the backfill
// script sends ZERO new Telegram messages for the 6 orphaned pre-N3 posts.
//
// The 6 orphans were published before N3 deployed (chainSlug was not stored at
// publish time). Their state entries have no chainSlug, so StoredPosts() skips
// them. After the backfill adds chainSlug="ethereum", they enter the retract
// pass and are edited to RETRACTED state — but never sent as new messages.
//
// Why zero new messages is guaranteed:
//   - LatestPosts() (the feed) has a server-side removed_eq:false filter.
//     Retracted posts are permanently excluded from the feed.
//   - State 1 (new → SendMessage) requires the post to be in the feed.
//   - Since the feed is empty (all 6 are removed=true), State 1 cannot fire.
//   - Only checkRetracts fires, which calls EditMessageText on existing messages.
//
// Mutation evidence: change EditMessageText to call SendMessage instead →
// sends jumps from 0 to 6 and the test fails immediately.

// TestOrphanBackfill_NoSpam seeds 6 orphaned state entries (matching the actual
// production state for ethereum-1 through ethereum-6), runs SetChainSlug on each
// to simulate the backfill, then runs PollOnce and asserts 0 sends and 6 edits.
func TestOrphanBackfill_NoSpam(t *testing.T) {
	// Production orphan entries as of 2026-07-13. ChainSlug intentionally
	// left empty — this is the pre-N3 state that the backfill patches.
	orphans := []struct {
		postID    string
		messageID int64
	}{
		{"ethereum-1", 14},
		{"ethereum-2", 18},
		{"ethereum-3", 23},
		{"ethereum-4", 24},
		{"ethereum-5", 25},
		{"ethereum-6", 27},
	}

	st := store.NewInMemory()
	for _, o := range orphans {
		// RegisterPost with empty chainSlug — simulates the pre-N3 state
		// (no chainSlug stored at publish time). StoredPosts() skips these.
		st.RegisterPost(o.postID, o.messageID, "")
	}

	// Simulate the backfill: SetChainSlug adds "ethereum" to each entry.
	// After this, StoredPosts() includes all 6 entries.
	for _, o := range orphans {
		st.SetChainSlug(o.postID, "ethereum")
	}

	// Sanity-check: all 6 are now visible to checkRetracts.
	if got := len(st.StoredPosts()); got != 6 {
		t.Fatalf("expected StoredPosts() to return 6 entries after backfill, got %d", got)
	}

	bot := &stubBot{}
	gql := &stubGQL{
		// Empty feed: LatestPosts returns nothing. The mesh gateway applies a
		// server-side removed_eq:false filter — retracted posts never appear.
		// This is the structural guarantee that SendMessage cannot fire.
		posts: []graphql.Post{},
		// PostById returns removed=true for all ethereum-N queries.
		postByIdFn: func(chainSlug, onchainID string) (*graphql.PostByIdResult, error) {
			if chainSlug == "ethereum" {
				return &graphql.PostByIdResult{
					Removed: true,
					Title:   "Test orphan retract",
				}, nil
			}
			return nil, nil
		},
	}

	svc := &notifier.Service{
		GQL:       gql,
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	edits := len(bot.edits)
	editedIDs := make(map[int64]bool, len(bot.edits))
	for _, e := range bot.edits {
		editedIDs[e.messageID] = true
	}
	bot.mu.Unlock()

	// PRIMARY ASSERTION: zero new messages. A failure here means a false alarm
	// in the channel — the most harmful possible outcome.
	if sends != 0 {
		t.Errorf("no-spam: expected 0 SendMessage calls, got %d — deployment would spam the channel!", sends)
	}

	// 6 retract edits — one per orphaned post.
	if edits != 6 {
		t.Errorf("no-spam: expected 6 EditMessageText calls (one per orphan), got %d", edits)
	}

	// Verify the correct message IDs were edited.
	expectedIDs := map[int64]bool{14: true, 18: true, 23: true, 24: true, 25: true, 27: true}
	for id := range expectedIDs {
		if !editedIDs[id] {
			t.Errorf("no-spam: expected edit on message_id=%d but it was not called", id)
		}
	}
	for id := range editedIDs {
		if !expectedIDs[id] {
			t.Errorf("no-spam: unexpected edit on message_id=%d", id)
		}
	}

	// All 6 posts must be marked retracted after PollOnce.
	for _, o := range orphans {
		if !st.IsRetracted(o.postID) {
			t.Errorf("no-spam: expected %s to be marked retracted after PollOnce, but IsRetracted=false", o.postID)
		}
	}
}

// ── poison-pill guard tests (issue #262, bug 2) ────────────────────────────
//
// These tests verify the retry-bound and plain-text fallback that prevent a
// single unrenderable post from looping indefinitely. The exact incident:
// ethereum-38 (not-new, not-mapped, State 5) failed every poll with a Telegram
// parse-entity 400, burning API calls for hours with no bound.
//
// Coverage required by the spec:
//   - Parse error triggers exactly one plain-text fallback.
//   - A successful plain-text fallback marks the post published.
//   - Permanent failure gives up after maxPublishAttempts and moves on.
//   - Transient failure keeps retrying (does NOT immediately give up).
//   - Give-up state survives a "restart" (store is pre-seeded with give-up flag).
//
// Test infrastructure: stubBot with sendMessageFn for sequencing different
// responses per call. stubBot is at our-code-to-our-code seam (service →
// TelegramBot interface) — the httptest.Server tests in classify_test.go
// cover the Telegram HTTP boundary.

// parseEntityErr returns the exact structured error telegram.Bot.SendMessage
// produces for a "can't parse entities" 400 response. Mirrors the exact
// observed description from the ethereum-38 incident. Constructed as a real
// *telegram.SendAPIError (not a hand-formatted string) so these tests
// exercise the same classification path production traffic does.
func parseEntityErr() error {
	return &telegram.SendAPIError{
		StatusCode:  400,
		ErrorCode:   400,
		Description: `Bad Request: can't parse entities: Empty attribute name in the tag "a" at byte offset 824`,
	}
}

// transientErr returns a representative transient error: a network-level
// failure that never got as far as a parsed Telegram API response (no
// *telegram.SendAPIError involved — see Bot.call). ClassifySendError
// defaults any non-SendAPIError to SendTransient.
func transientErr() error {
	return fmt.Errorf("do sendMessage: connection reset by peer")
}

// ethFingerprint mirrors notifier.contentFingerprint's format
// (ActionCount@LastUpdatedAt) for a post built by makeEthPost, so these
// tests can call Store.IsPublishGivenUp / MarkPublishGivenUp exactly as the
// service does (give-up is scoped to content, not the bare post id — issue
// #262 review, PR #265 blocker 2).
func ethFingerprint() string {
	p := makeEthPost("ethereum-38")
	return fmt.Sprintf("%d@%s", p.ActionCount, p.LastUpdatedAt)
}

// makeEthState38 sets up an in-memory store where ethereum-38 is below the
// high-water mark but NOT in the Posts map — reproducing the State 5 scenario
// that triggered the incident.
func makeEthState38() *store.Store {
	st := store.NewInMemory()
	// ethereum-39 was published, so ethereum-38 is "not new".
	st.SetLastSeen("ethereum", "ethereum-39")
	// ethereum-38 is intentionally absent from the Posts map.
	return st
}

// makeSvcForPoisonPill builds a minimal Service wired to the given store and bot.
func makeSvcForPoisonPill(t *testing.T, st *store.Store, bot *stubBot, posts []graphql.Post) *notifier.Service {
	t.Helper()
	return &notifier.Service{
		GQL:       &stubGQL{posts: posts},
		Bot:       bot,
		Store:     st,
		ChannelID: "@testchan",
		SiteURL:   "https://thatsrekt.com",
		Logger:    makeTestLogger(),
	}
}

// TestFallback_ParseErrorTriggersPlainText verifies that a parse-entity error
// on the HTML send triggers exactly one plain-text fallback attempt (not a
// second HTML attempt). The parseMode of each call to SendMessage is recorded
// and checked.
//
// Mutation evidence:
//
//	Sabotage: remove the IsParseError branch in publishWithFallback so it
//	          always returns the HTML error without trying plain text.
//	Result:   bot.sends has exactly 1 call (HTML only), plain-text call never
//	          fires → this test fails on the sends count check.
func TestFallback_ParseErrorTriggersPlainText(t *testing.T) {
	st := makeEthState38()
	bot := &stubBot{}
	callCount := 0
	bot.sendMessageFn = func(_, _, parseMode string) (int64, error) {
		callCount++
		if parseMode == "HTML" {
			return 0, parseEntityErr()
		}
		// Plain-text call succeeds.
		return 99, nil
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := bot.sends
	bot.mu.Unlock()

	// Must have exactly 2 sends: 1 HTML attempt + 1 plain-text fallback.
	if len(sends) != 2 {
		t.Fatalf("expected 2 SendMessage calls (HTML + plain-text), got %d", len(sends))
	}
	if sends[0].parseMode != "HTML" {
		t.Errorf("first call: expected parseMode=HTML, got %q", sends[0].parseMode)
	}
	if sends[1].parseMode != "" {
		t.Errorf("second call (plain-text fallback): expected parseMode=\"\", got %q", sends[1].parseMode)
	}
}

// TestFallback_PlainTextSuccessMarksPublished verifies that a successful
// plain-text fallback registers the post in the store so subsequent polls
// treat it as published (not as a State 5 fallback requiring a new send).
//
// Mutation evidence:
//
//	Sabotage: remove the registerPublished call in the plain-text fallback
//	          branch of publishWithFallback.
//	Result:   MessageIDFor returns (0, false) after the poll — the post is
//	          not in the store — and this test fails on the MessageIDFor check.
func TestFallback_PlainTextSuccessMarksPublished(t *testing.T) {
	st := makeEthState38()
	bot := &stubBot{}
	bot.sendMessageFn = func(_, _, parseMode string) (int64, error) {
		if parseMode == "HTML" {
			return 0, parseEntityErr()
		}
		return 77, nil // plain text succeeds with message_id=77
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})
	svc.PollOnce(context.Background())

	// The post must now be in the store (registered on plain-text success).
	msgID, known := st.MessageIDFor("ethereum-38")
	if !known {
		t.Fatalf("post must be registered in store after plain-text fallback success, got known=false")
	}
	if msgID != 77 {
		t.Errorf("expected stored message_id=77, got %d", msgID)
	}

	// No failed attempts must remain — RegisterPost clears them.
	if c := st.PublishAttemptCount("ethereum-38"); c != 0 {
		t.Errorf("expected 0 failed attempts after success, got %d", c)
	}
	// Not given up (success, not failure).
	if st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Errorf("post must not be marked given-up after a successful publish")
	}
}

// TestPoisonPill_PermanentErrorGivesUpAfterN verifies the core of the fix:
// after maxPublishAttempts (5) failed attempts in State 5, the post is
// permanently marked as given-up and subsequent polls skip it without calling
// SendMessage again.
//
// Mutation evidence:
//
//	Sabotage: change the give-up condition from `attempts >= maxPublishAttempts`
//	          to `attempts > maxPublishAttempts * 10` (effectively never give up).
//	Result:   poll 6 makes another SendMessage call → sends count is 6 not 5 →
//	          this test fails on the "no more calls after give-up" assertion.
func TestPoisonPill_PermanentErrorGivesUpAfterN(t *testing.T) {
	const n = 5 // must match notifier.maxPublishAttempts
	st := makeEthState38()
	bot := &stubBot{}
	// Always return a permanent, structured API error (e.g. chat not found —
	// ErrorCode 400, not in the transient {429,500,502,503} set).
	permanentErr := &telegram.SendAPIError{StatusCode: 400, ErrorCode: 400, Description: "Bad Request: chat not found"}
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		return 0, permanentErr
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	// Run N polls — each must attempt one send (permanent error, no fallback).
	for i := 1; i <= n; i++ {
		svc.PollOnce(context.Background())
	}

	bot.mu.Lock()
	sendsAfterN := len(bot.sends)
	bot.mu.Unlock()

	if sendsAfterN != n {
		t.Errorf("expected %d sends over %d polls, got %d", n, n, sendsAfterN)
	}

	// Post must be marked given-up after the N-th failure.
	if !st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("post must be marked given-up after %d failures, IsPublishGivenUp=false", n)
	}

	// Poll N+1: the give-up flag must prevent any additional SendMessage call.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sendsAfterGiveUp := len(bot.sends)
	bot.mu.Unlock()

	if sendsAfterGiveUp != n {
		t.Errorf("expected no additional sends after give-up, got %d total (was %d before give-up poll)",
			sendsAfterGiveUp, n)
	}
}

// TestPoisonPill_TransientErrorRetries verifies that a transient (network)
// error does NOT give up AND does NOT consume the attempt budget at all
// (issue #262 review, PR #265 blocker 1 — this assertion was corrected from
// the pre-review version, which asserted a transient failure DOES count as 1
// attempt; that was exactly the bug: enough transient failures would
// eventually exhaust the budget and permanently discard the alert. See
// TestTransientOutage_PostStillPublishesAfterRecovery for the sustained-
// outage reproduction the review specifically asked for.)
//
// Mutation evidence:
//
//	Sabotage: treat every error as non-transient regardless of
//	          ClassifySendError's result.
//	Result:   PublishAttemptCount is 1 (not 0) after poll 1 — this test fails
//	          on the attempt-count assertion.
func TestPoisonPill_TransientErrorRetries(t *testing.T) {
	st := makeEthState38()
	bot := &stubBot{}
	// Transient error on first poll, success on second.
	callCount := 0
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		callCount++
		if callCount == 1 {
			return 0, transientErr()
		}
		return 42, nil
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	// Poll 1: transient failure. Must NOT give up, must NOT consume budget.
	svc.PollOnce(context.Background())

	if st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("post must not be given-up after only 1 transient failure (limit is %d)", 5)
	}
	if c := st.PublishAttemptCount("ethereum-38"); c != 0 {
		t.Errorf("transient failure must NOT consume the attempt budget, got %d", c)
	}

	// Poll 2: succeeds. Post must now be registered, attempts cleared.
	svc.PollOnce(context.Background())

	msgID, known := st.MessageIDFor("ethereum-38")
	if !known {
		t.Fatalf("post must be registered after successful retry, got known=false")
	}
	if msgID != 42 {
		t.Errorf("expected message_id=42 after retry success, got %d", msgID)
	}
	if st.PublishAttemptCount("ethereum-38") != 0 {
		t.Errorf("expected 0 attempts after success, got %d", st.PublishAttemptCount("ethereum-38"))
	}
}

// TestPoisonPill_GiveUpStateSurvivesRestart verifies that a post marked as
// given-up in the store is still skipped after a "restart" (simulated by
// constructing a new Service backed by the same already-mutated store). In
// production, the store is loaded from S3; here we reuse the in-memory store
// directly, which is equivalent from the service's perspective.
//
// Mutation evidence:
//
//	Sabotage: remove the IsPublishGivenUp check in the State 5 handler.
//	Result:   poll after restart attempts a send even though the post is
//	          given-up → sends count is 1 instead of 0 → this test fails.
func TestPoisonPill_GiveUpStateSurvivesRestart(t *testing.T) {
	// Arrange: store already has give-up flag set for ethereum-38 (state from
	// a previous session that ran out of attempts).
	st := makeEthState38()
	st.MarkPublishGivenUp("ethereum-38", ethFingerprint())

	bot := &stubBot{}
	post := makeEthPost("ethereum-38")
	// New service instance with same store — simulates service restart.
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	bot.mu.Unlock()

	if sends != 0 {
		t.Errorf("restart: give-up state not respected — got %d send(s), expected 0", sends)
	}
}

// TestPoisonPill_ParseErrorGiveUpAfterN verifies that when both the HTML and
// plain-text sends fail NON-transiently, the (HTML+fallback) pair counts as
// ONE failed attempt. After maxPublishAttempts such pairs, the post is given
// up.
//
// The plain-text failure must be non-transient for this scenario to make
// sense post-blocker-1-fix: if it were transient, the round would never
// consume the budget at all and the post would retry forever rather than
// give up (which is the correct behaviour for a genuine outage — see
// TestTransientOutage_PostStillPublishesAfterRecovery — but not what this
// test is verifying). "Not enough rights to send text messages" models a
// channel-permission failure that also breaks the plain-text fallback.
//
// This guards against a regression where the parse-error path somehow resets
// or double-counts the attempt counter.
func TestPoisonPill_ParseErrorGiveUpAfterN(t *testing.T) {
	const n = 5 // must match notifier.maxPublishAttempts
	st := makeEthState38()
	bot := &stubBot{}
	// Both HTML and plain text always fail; the plain-text failure is
	// non-transient (permanent, channel-permission style).
	plainErr := &telegram.SendAPIError{StatusCode: 400, ErrorCode: 400, Description: "Bad Request: not enough rights to send text messages"}
	bot.sendMessageFn = func(_, _, parseMode string) (int64, error) {
		if parseMode == "HTML" {
			return 0, parseEntityErr()
		}
		return 0, plainErr
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	for i := 1; i <= n; i++ {
		svc.PollOnce(context.Background())
	}

	// N polls × 2 sends per poll (HTML + plain-text fallback) = 2N calls.
	bot.mu.Lock()
	totalSends := len(bot.sends)
	bot.mu.Unlock()

	if totalSends != 2*n {
		t.Errorf("expected %d SendMessage calls (%d polls × 2 attempts), got %d", 2*n, n, totalSends)
	}

	// Attempt counter must reflect N (each poll = one failed round).
	if c := st.PublishAttemptCount("ethereum-38"); c != n {
		t.Errorf("expected %d failed attempt(s), got %d", n, c)
	}

	// Post must be marked given-up.
	if !st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("post must be given-up after %d parse-error rounds, IsPublishGivenUp=false", n)
	}

	// Poll N+1: no more calls.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sendsAfterGiveUp := len(bot.sends)
	bot.mu.Unlock()

	if sendsAfterGiveUp != 2*n {
		t.Errorf("expected no additional sends after give-up, got %d total", sendsAfterGiveUp)
	}
}

// TestPoisonPill_State1_NewPostGivesUpAfterN verifies that the poison-pill
// guard also applies to State 1 (brand-new posts), not just State 5.
// After maxPublishAttempts failures, the post is given up AND the high-water
// mark is advanced so the post stops being treated as new.
//
// Mutation evidence:
//
//	Sabotage: remove the IsPublishGivenUp check and attempt counter from the
//	          State 1 handler.
//	Result:   after N polls the post is still not given-up → poll N+1 makes
//	          another send → this test fails on the "no sends after give-up" assertion.
func TestPoisonPill_State1_NewPostGivesUpAfterN(t *testing.T) {
	const n = 5
	st := store.NewInMemory()
	// No last-seen: ethereum-38 is new (State 1).

	bot := &stubBot{}
	permanentErr := &telegram.SendAPIError{StatusCode: 400, ErrorCode: 400, Description: "Bad Request: chat not found"}
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		return 0, permanentErr
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	for i := 1; i <= n; i++ {
		svc.PollOnce(context.Background())
	}

	// After N failures, must be given-up.
	if !st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("State 1 new post: must be given-up after %d failures", n)
	}

	// High-water mark must have advanced to ethereum-38 on the give-up cycle
	// so that the post is no longer treated as new.
	if got := st.LastSeen("ethereum"); got != "ethereum-38" {
		t.Errorf("expected lastSeen=ethereum-38 after give-up, got %q", got)
	}

	// Poll N+1: give-up flag respected in State 1 path as well.
	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sendsAfterGiveUp := len(bot.sends)
	bot.mu.Unlock()

	if sendsAfterGiveUp != n {
		t.Errorf("State 1 give-up: expected no additional sends after give-up, got %d total", sendsAfterGiveUp)
	}
}

// ---- PR #265 review blockers (issue #262 follow-up) -----------------------

// TestTransientOutage_PostStillPublishesAfterRecovery is the required
// reproduction for review blocker 1: a sustained Telegram/network outage
// (5 consecutive transient failures — enough to exhaust the OLD unconditional
// maxPublishAttempts budget) must NOT permanently discard the alert. Once
// Telegram recovers, the post must still publish.
//
// Against the pre-fix code (both call sites increment the attempt counter
// unconditionally on any error), this test fails: the post is marked
// given-up after 5 transient failures and poll 6's recovery never has a
// chance to publish.
func TestTransientOutage_PostStillPublishesAfterRecovery(t *testing.T) {
	st := makeEthState38()
	bot := &stubBot{}
	callCount := 0
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		callCount++
		if callCount <= 5 {
			return 0, transientErr()
		}
		return 55, nil
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	// 5 polls of sustained transient failure — old code's entire budget.
	for i := 1; i <= 5; i++ {
		svc.PollOnce(context.Background())
	}
	if st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("must not be given up after transient failures alone (5 polls)")
	}

	// Poll 6: Telegram recovers.
	svc.PollOnce(context.Background())

	msgID, known := st.MessageIDFor("ethereum-38")
	if !known {
		t.Fatalf("ALERT LOST: post never published even after the transient outage recovered")
	}
	if msgID != 55 {
		t.Errorf("expected message_id=55 after recovery, got %d", msgID)
	}
	if st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Errorf("post must not be given-up after a successful publish")
	}
}

// TestAmendmentAfterGiveUp_Republishes is the required reproduction for
// review blocker 2: a post that has been given up on must republish once its
// on-chain content changes (an amendment, or — as with the real ethereum-38
// incident — a notifier deploy that fixes how the post renders). Give-up
// must not be a permanent tombstone keyed on the bare post id.
//
// Against the pre-fix code (give-up is a bare postID -> bool flag, checked
// before any fallback publish is attempted), this test fails: zero further
// sends occur even though the amended content is perfectly renderable.
func TestAmendmentAfterGiveUp_Republishes(t *testing.T) {
	st := store.NewInMemory()
	// No last-seen: ethereum-38 is new (State 1).

	bot := &stubBot{}
	permanentErr := &telegram.SendAPIError{StatusCode: 400, ErrorCode: 400, Description: "Bad Request: chat not found"}
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		return 0, permanentErr
	}

	post := makeEthPost("ethereum-38")
	svc := makeSvcForPoisonPill(t, st, bot, []graphql.Post{post})

	// Exhaust the budget on the original content.
	for i := 1; i <= 5; i++ {
		svc.PollOnce(context.Background())
	}
	if !st.IsPublishGivenUp("ethereum-38", ethFingerprint()) {
		t.Fatalf("setup: post must be given-up after 5 failures")
	}

	// A deploy fixes the rendering (or the poster amends the note) — Telegram
	// now accepts the send. Content changes (ActionCount bump) so a fresh
	// poll must retry rather than staying silently suppressed.
	bot.sendMessageFn = func(_, _, _ string) (int64, error) {
		return 200, nil
	}
	amended := post
	amended.ActionCount = 2
	amended.LastUpdatedAt = "2026-06-01T01:00:00Z"

	svc2 := makeSvcForPoisonPill(t, st, bot, []graphql.Post{amended})
	for i := 1; i <= 5; i++ {
		svc2.PollOnce(context.Background())
	}

	msgID, known := st.MessageIDFor("ethereum-38")
	if !known {
		t.Fatalf("amendment after give-up is permanently suppressed — alert never reaches the channel even though the content is now renderable and Telegram now accepts it")
	}
	if msgID != 200 {
		t.Errorf("expected message_id=200 after republish, got %d", msgID)
	}
}

// TestFreshState_OldPostsNeverFlood is the go-live guard for a notifier that
// starts with empty state (lost or new S3 bucket). Every post in the window is
// older than MaxRepublishAge, so NONE may be sent — not just the first one per
// chain. Before the fix, the first old post set the high-water mark and every
// later (higher-id) old post on that chain was published as "new".
func TestFreshState_OldPostsNeverFlood(t *testing.T) {
	st := store.NewInMemory()
	bot := &stubBot{}
	var posts []graphql.Post
	for _, id := range []string{"ethereum-70", "ethereum-71", "ethereum-72", "base-9", "base-10"} {
		p := makeEthPost(id)
		if strings.HasPrefix(id, "base-") {
			p.Chain.Slug = "base"
		}
		posts = append(posts, p) // CreatedAtTimestamp 2026-06-01: months old
	}
	svc := &notifier.Service{
		GQL: &stubGQL{posts: posts}, Bot: bot, Store: st,
		ChannelID: "@testchan", SiteURL: "https://thatsrekt.com", Logger: makeTestLogger(),
		MaxRepublishAge: time.Hour,
		Now:             func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) },
	}

	svc.PollOnce(context.Background())

	bot.mu.Lock()
	sends := len(bot.sends)
	bot.mu.Unlock()
	if sends != 0 {
		t.Fatalf("fresh state must not republish old posts: got %d sends", sends)
	}
	if got := st.LastSeen("ethereum"); got != "ethereum-72" {
		t.Errorf("ethereum high-water mark: want ethereum-72, got %q", got)
	}
	if got := st.LastSeen("base"); got != "base-10" {
		t.Errorf("base high-water mark: want base-10, got %q", got)
	}

	// A genuinely new post after seeding is still published.
	fresh := makeEthPost("ethereum-73")
	fresh.CreatedAtTimestamp = "2026-12-03T23:30:00Z"
	svc.GQL = &stubGQL{posts: append(posts, fresh)}
	svc.PollOnce(context.Background())
	bot.mu.Lock()
	sends = len(bot.sends)
	bot.mu.Unlock()
	if sends != 1 {
		t.Fatalf("new post after seeding: want 1 send, got %d", sends)
	}
}
