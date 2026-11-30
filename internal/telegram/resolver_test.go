package telegram

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
)

func TestResolver_BasicParsing(t *testing.T) {
	resolver := NewResolver(nil, nil)
	ctx := context.Background()

	// 1. Empty ref -> ErrInvalidArgs
	_, _, err := resolver.ResolveUser(ctx, "")
	if !errors.Is(err, core.ErrInvalidArgs) {
		t.Errorf("expected ErrInvalidArgs for empty user ref, got %v", err)
	}

	_, err = resolver.ResolveChat(ctx, "   ")
	if !errors.Is(err, core.ErrInvalidArgs) {
		t.Errorf("expected ErrInvalidArgs for empty chat ref, got %v", err)
	}

	// 2. Numeric user ID without access hash fails closed (§2 Bug 16/18)
	_, _, err = resolver.ResolveUser(ctx, "12345678")
	if !errors.Is(err, core.ErrAccessHashMissing) {
		t.Fatalf("expected ErrAccessHashMissing for numeric user without access hash, got %v", err)
	}

	// 3. Numeric basic chat ID fallback
	cPeer, err := resolver.ResolveChat(ctx, "888777")
	if err != nil {
		t.Fatalf("unexpected error resolving numeric chat: %v", err)
	}
	if cp, ok := cPeer.(*tg.InputPeerChat); !ok || cp.ChatID != 888777 {
		t.Errorf("expected *tg.InputPeerChat with ID 888777, got %+v", cPeer)
	}

	// 4. Numeric supergroup/channel ID without access hash fails closed
	_, err = resolver.ResolveChat(ctx, "-1001234567890")
	if !errors.Is(err, core.ErrAccessHashMissing) {
		t.Fatalf("expected ErrAccessHashMissing for numeric channel without access hash, got %v", err)
	}

	// 4b. Numeric legacy basic chat ID with negative non--100 prefix (Bug 8 fix)
	basicPeer, err := resolver.ResolveChat(ctx, "-12345")
	if err != nil {
		t.Fatalf("unexpected error resolving -12345 basic group: %v", err)
	}
	if bp, ok := basicPeer.(*tg.InputPeerChat); !ok || bp.ChatID != 12345 {
		t.Errorf("expected *tg.InputPeerChat with ID 12345, got %+v", basicPeer)
	}

	// 5. Unknown username without API/peerManager -> ErrNotFound
	_, _, err = resolver.ResolveUser(ctx, "@nonexistent")
	if !errors.Is(err, core.ErrNotFound) {
		t.Errorf("expected ErrNotFound for nonexistent username, got %v", err)
	}

	// 6. Test Resolve unified
	selfPeer, err := resolver.Resolve(ctx, "self")
	if err != nil {
		t.Fatalf("unexpected error resolving self: %v", err)
	}
	if _, ok := selfPeer.(*tg.InputPeerSelf); !ok {
		t.Errorf("expected *tg.InputPeerSelf, got %T", selfPeer)
	}

	// Basic group via unified Resolve (positive ID resolves to basic chat since user has no access hash)
	basicPos, err := resolver.Resolve(ctx, "999888")
	if err != nil {
		t.Fatalf("unexpected error resolving basic chat via unified Resolve: %v", err)
	}
	if cp, ok := basicPos.(*tg.InputPeerChat); !ok || cp.ChatID != 999888 {
		t.Errorf("expected *tg.InputPeerChat with ID 999888, got %+v", basicPos)
	}

	// Negative basic group via unified Resolve
	basicUnified, err := resolver.Resolve(ctx, "-54321")
	if err != nil {
		t.Fatalf("unexpected error resolving basic group via unified Resolve: %v", err)
	}
	if bp, ok := basicUnified.(*tg.InputPeerChat); !ok || bp.ChatID != 54321 {
		t.Errorf("expected *tg.InputPeerChat with ID 54321, got %+v", basicUnified)
	}

	// Channel without access hash via unified Resolve fails
	_, err = resolver.Resolve(ctx, "-100987654321")
	if err == nil {
		t.Fatalf("expected error resolving channel without access hash, got nil")
	}
}

func TestResolver_WithStorage_GuaranteedAccessHash(t *testing.T) {
	ctx := context.Background()
	db, err := database.Open(fmt.Sprintf("file:resolver_test_%d?mode=memory&cache=shared", time.Now().UnixNano()))
	if err != nil {
		t.Fatalf("failed to open in-memory db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	storage := NewPeerStorage(db)
	resolver := NewResolver(nil, nil)
	resolver.SetStorage(storage)

	// 1. Unknown user with storage configured -> ErrAccessHashMissing (NOT fake user with AccessHash: 0)
	_, _, err = resolver.ResolveUser(ctx, "999888777")
	if !errors.Is(err, core.ErrAccessHashMissing) {
		t.Errorf("expected ErrAccessHashMissing for uncached user with storage, got %v", err)
	}

	// 2. Unknown channel with storage configured -> ErrAccessHashMissing
	_, err = resolver.ResolveChat(ctx, "-1001234567890")
	if !errors.Is(err, core.ErrAccessHashMissing) {
		t.Errorf("expected ErrAccessHashMissing for uncached channel with storage, got %v", err)
	}

	// 3. User present in storage with AccessHash -> Success
	_ = storage.Save(ctx, peers.Key{Prefix: "user", ID: 112233}, peers.Value{AccessHash: 778899})
	uPeer, uid, err := resolver.ResolveUser(ctx, "112233")
	if err != nil {
		t.Fatalf("unexpected error resolving cached user: %v", err)
	}
	if uid != 112233 {
		t.Errorf("expected uid 112233, got %d", uid)
	}
	if up, ok := uPeer.(*tg.InputPeerUser); !ok || up.AccessHash != 778899 {
		t.Errorf("expected *tg.InputPeerUser with AccessHash 778899, got %+v", uPeer)
	}

	// 4. Positive basic group ID: should resolve to InputPeerChat and NOT be shadowed by fake user
	chatPeer, err := resolver.Resolve(ctx, "888777")
	if err != nil {
		t.Fatalf("unexpected error resolving basic chat: %v", err)
	}
	if cp, ok := chatPeer.(*tg.InputPeerChat); !ok || cp.ChatID != 888777 {
		t.Errorf("expected *tg.InputPeerChat with ID 888777, got %+v", chatPeer)
	}
}

func TestResolver_CloseCancelsLifecycleContext(t *testing.T) {
	r := NewResolver(nil, nil)
	if r.lifecycleCtx == nil {
		t.Fatal("expected lifecycleCtx to be initialized")
	}
	if err := r.lifecycleCtx.Err(); err != nil {
		t.Fatalf("expected lifecycleCtx to be active, got: %v", err)
	}

	if err := r.Close(); err != nil {
		t.Fatalf("expected Close to succeed, got: %v", err)
	}
	if !errors.Is(r.lifecycleCtx.Err(), context.Canceled) {
		t.Fatalf("expected lifecycleCtx to be canceled after Close, got: %v", r.lifecycleCtx.Err())
	}
}

func TestResolver_NumericSupergroupIDResolution(t *testing.T) {
	ctx := context.Background()
	const rawID = "-1002091172531"
	const chanID int64 = 2091172531
	const accessHash int64 = 778899001122

	// 1. Without AccessHash -> ErrAccessHashMissing via Resolve() (not swallowed as ErrNotFound).
	rEmpty := NewResolver(nil, nil)
	if _, err := rEmpty.Resolve(ctx, rawID); !errors.Is(err, core.ErrAccessHashMissing) {
		t.Fatalf("Resolve(%q) without access hash = %v, want ErrAccessHashMissing", rawID, err)
	}

	// 2. Numeric negative ID must NOT invoke ResolveUser().
	rNoUser := NewResolver(nil, nil)
	resolveUserCalled := false
	rNoUser.onResolveUser = func() { resolveUserCalled = true }
	rNoUser.cache.Set("channel", "2091172531", "channel", chanID, accessHash)
	peer, err := rNoUser.Resolve(ctx, rawID)
	if err != nil {
		t.Fatalf("Resolve(%q) with channel cache error = %v", rawID, err)
	}
	if resolveUserCalled {
		t.Fatalf("Resolve(%q) unexpectedly invoked ResolveUser()", rawID)
	}
	chPeer, ok := peer.(*tg.InputPeerChannel)
	if !ok || chPeer.ChannelID != chanID || chPeer.AccessHash != accessHash {
		t.Fatalf("Resolve(%q) = %#v, want InputPeerChannel{ID:%d, Hash:%d}", rawID, peer, chanID, accessHash)
	}

	// 3. Persistent PeerStorage lookup when memory cache misses.
	db, err := database.Open(fmt.Sprintf("file:resolver_sg_%d?mode=memory&cache=shared", time.Now().UnixNano()))
	if err != nil {
		t.Fatalf("failed to open in-memory db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	memStore := NewPeerStorage(db)
	if err := memStore.Save(ctx, peers.Key{Prefix: "channel", ID: chanID}, peers.Value{AccessHash: accessHash}); err != nil {
		t.Fatal(err)
	}
	rStore := NewResolver(nil, nil)
	rStore.SetStorage(memStore)
	peer2, err := rStore.Resolve(ctx, rawID)
	if err != nil {
		t.Fatalf("Resolve(%q) from PeerStorage error = %v", rawID, err)
	}
	chPeer2, ok := peer2.(*tg.InputPeerChannel)
	if !ok || chPeer2.ChannelID != chanID || chPeer2.AccessHash != accessHash {
		t.Fatalf("Resolve(%q) from storage = %#v, want InputPeerChannel{ID:%d, Hash:%d}", rawID, peer2, chanID, accessHash)
	}
}

func TestResolverCacheUser_PopulatesNumericAndUsernameLookup(t *testing.T) {
	r := NewResolver(nil, nil)
	r.CacheUser(949972186, 777888999, "pmuser")

	peer, id, err := r.ResolveUser(context.Background(), "949972186")
	if err != nil || id != 949972186 {
		t.Fatalf("expected cached user 949972186, got id=%d err=%v", id, err)
	}
	if up, ok := peer.(*tg.InputPeerUser); !ok || up.AccessHash != 777888999 {
		t.Fatalf("expected AccessHash 777888999, got %#v", peer)
	}

	peer2, id2, err2 := r.ResolveUser(context.Background(), "@pmuser")
	if err2 != nil || id2 != 949972186 {
		t.Fatalf("expected cached username @pmuser -> 949972186, got id=%d err=%v", id2, err2)
	}
	if up, ok := peer2.(*tg.InputPeerUser); !ok || up.AccessHash != 777888999 {
		t.Fatalf("expected AccessHash 777888999 via username, got %#v", peer2)
	}
}
