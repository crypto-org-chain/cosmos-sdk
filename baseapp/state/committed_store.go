package state

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	"github.com/cosmos/cosmos-sdk/store/v2/transient"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
)

// committedStore branches the last committed version. A versioned multi-store hands out transient and object
// stores live, so they are replaced by empty private ones: empty is their committed content.
type committedStore struct {
	snapshot      storetypes.CacheMultiStore
	privateStores sync.Map

	// Set only for a branch that must be closed. Best effort: an unpinned reader's next lookup panics, but a
	// store it already holds keeps reading the released branch, which the multi-store may have freed.
	released atomic.Bool
}

var _ storetypes.CacheMultiStore = (*committedStore)(nil)

const (
	releasedPanic = "check state store used after it was replaced: pin the state, or read it again after Commit"
	writePanic    = "check state is never written to the stores it branches"
)

// branchCommitted returns a nil release when there is nothing to free. On error it falls back to the live
// stores, still usable. Limits:
//   - With no committed version yet it branches the live stores, so a new chain's first block is not isolated.
//   - Isolation needs CacheMultiStoreWithVersion(latest) to return a snapshot.
//   - A pin does not stop IAVL pruning: a run spanning more than pruning-keep-recent commits (one more with
//     async pruning, the default) can hit a pruned version; a point read panics, which RunTx returns as an
//     error once its context is built, and an iterator can end early with no error.
//   - In an app whose go.mod lacks this repo's iavl replace, IAVL fast nodes can return the committing
//     version's values (cosmos/iavl#1171).
//   - Stores that are neither IAVL nor reset on commit, such as memory stores, stay live.
func branchCommitted(cms storetypes.CommitMultiStore, logger log.Logger) (storetypes.CacheMultiStore, func(), error) {
	version := cms.LatestVersion()
	if version == 0 {
		return cms.CacheMultiStore(), nil, nil
	}

	snapshot, err := cms.CacheMultiStoreWithVersion(version)
	if err != nil {
		// Not a panic: check state is node-local and the next commit retries.
		logger.Error("check state cannot branch the committed version and reads the live stores until the next commit", "version", version, "err", err)
		return cms.CacheMultiStore(), nil, err
	}

	store := &committedStore{snapshot: snapshot}
	closer, ok := snapshot.(io.Closer)
	if !ok {
		return store, nil, nil
	}

	return store, func() {
		store.released.Store(true)
		if err := closer.Close(); err != nil {
			logger.Error("failed to close the committed store branch", "version", version, "err", err)
		}
	}, nil
}

// GetStore tells the stores that reset on commit apart by key type: a branch
// of a transient store reports the type of its in-memory backend, not its own.
func (s *committedStore) GetStore(key storetypes.StoreKey) storetypes.Store {
	if s.released.Load() {
		panic(releasedPanic)
	}

	var empty func() storetypes.CacheWrap
	switch key.(type) {
	case *storetypes.TransientStoreKey:
		empty = func() storetypes.CacheWrap { return transient.NewStore().CacheWrap() }
	case *storetypes.ObjectStoreKey:
		empty = func() storetypes.CacheWrap { return transient.NewObjStore().CacheWrap() }
	default:
		return s.snapshot.GetStore(key)
	}

	private, ok := s.privateStores.Load(key)
	if !ok {
		// Panics for a key that is not mounted, like any other multi-store.
		s.snapshot.GetStore(key)
		private, _ = s.privateStores.LoadOrStore(key, empty())
	}
	return private.(storetypes.Store)
}

func (s *committedStore) GetKVStore(key storetypes.StoreKey) storetypes.KVStore {
	store, ok := s.GetStore(key).(storetypes.KVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not KVStore", key))
	}
	return store
}

func (s *committedStore) GetObjKVStore(key storetypes.StoreKey) storetypes.ObjKVStore {
	store, ok := s.GetStore(key).(storetypes.ObjKVStore)
	if !ok {
		panic(fmt.Sprintf("store with key %v is not ObjKVStore", key))
	}
	return store
}

func (s *committedStore) CacheMultiStore() storetypes.CacheMultiStore {
	return cachemulti.NewFromParent(func(key storetypes.StoreKey) storetypes.CacheWrapper {
		return s.GetStore(key)
	})
}

func (s *committedStore) CacheWrap() storetypes.CacheWrap {
	return s.CacheMultiStore().(storetypes.CacheWrap)
}

func (s *committedStore) GetStoreType() storetypes.StoreType {
	return s.snapshot.GetStoreType()
}

func (s *committedStore) LatestVersion() int64 {
	return s.snapshot.LatestVersion()
}

func (s *committedStore) CacheMultiStoreWithVersion(version int64) (storetypes.CacheMultiStore, error) {
	return s.snapshot.CacheMultiStoreWithVersion(version)
}

func (s *committedStore) Write() {
	panic(writePanic)
}
