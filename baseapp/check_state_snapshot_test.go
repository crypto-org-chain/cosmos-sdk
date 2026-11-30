package baseapp_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/suite"

	"github.com/cosmos/cosmos-sdk/baseapp"
	baseapptestutil "github.com/cosmos/cosmos-sdk/baseapp/testutil"
	"github.com/cosmos/cosmos-sdk/store/v2/cache"
	pruningtypes "github.com/cosmos/cosmos-sdk/store/v2/pruning/types"
	"github.com/cosmos/cosmos-sdk/store/v2/snapshots"
	snapshottypes "github.com/cosmos/cosmos-sdk/store/v2/snapshots/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

const snapshotTestKeys = 8

var (
	snapshotTransientKey = storetypes.NewTransientStoreKey("snapshot-transient")
	snapshotObjectKey    = storetypes.NewObjectStoreKey("snapshot-object")
)

type CheckStateSnapshotSuite struct {
	suite.Suite

	app     *baseapp.BaseApp
	cms     *baseapptestutil.ClosableCommitMultiStore
	txBytes []byte
	// db and paramDB outlive the app, so openApp can restart it on them.
	db, paramDB *dbm.MemDB

	// antePanic, when set, is what the ante handler panics with.
	antePanic any
	// prepareCheckState, when set, runs as the app's PrepareCheckStater.
	prepareCheckState func(sdk.Context)
	// checkRead, when set, replaces observe as what the ante handler reads.
	checkRead func(sdk.Context)

	// commitStarted is the highest block whose Commit has begun; a check-state
	// read of anything newer saw uncommitted state.
	commitStarted atomic.Int64
	reads         atomic.Int64

	mu         sync.Mutex
	violations []string
}

func TestCheckStateSnapshotSuite(t *testing.T) {
	suite.Run(t, new(CheckStateSnapshotSuite))
}

func (s *CheckStateSnapshotSuite) SetupTest() {
	s.setup(false)
}

func (s *CheckStateSnapshotSuite) setup(unclosableBranches bool, opts ...func(*baseapp.BaseApp)) {
	s.newApp(unclosableBranches, opts...)
	s.initChain()
	s.commitBlock(1)
}

func (s *CheckStateSnapshotSuite) initChain() {
	_, err := s.app.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{}})
	s.Require().NoError(err)
}

// newApp leaves the app with no committed version; unclosableBranches gives check state a
// branch with nothing to close, which is all an unpinned reader can use across a Commit.
func (s *CheckStateSnapshotSuite) newApp(unclosableBranches bool, opts ...func(*baseapp.BaseApp)) {
	s.commitStarted.Store(0)
	s.reads.Store(0)
	s.violations = nil
	s.antePanic = nil
	s.prepareCheckState = nil
	s.checkRead = nil

	s.db, s.paramDB = dbm.NewMemDB(), dbm.NewMemDB()
	s.openApp(unclosableBranches, opts...)
}

// openApp called again is a node restart: the new app loads the last commit and gets no InitChain.
func (s *CheckStateSnapshotSuite) openApp(unclosableBranches bool, opts ...func(*baseapp.BaseApp)) {
	wire := func(app *baseapp.BaseApp) {
		app.SetPrepareCheckStater(func(ctx sdk.Context) {
			if s.prepareCheckState != nil {
				s.prepareCheckState(ctx)
			}
		})
		s.cms = &baseapptestutil.ClosableCommitMultiStore{CommitMultiStore: app.CommitMultiStore(), UnclosableBranches: unclosableBranches}
		app.SetCMS(s.cms)
		app.MountStores(snapshotTransientKey, snapshotObjectKey)
		app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
			writeBlockHeight(ctx)
			s.checkPreviousBlock(ctx)
			return sdk.BeginBlock{}, nil
		})
		app.SetAnteHandler(func(ctx sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) {
			if s.antePanic != nil {
				panic(s.antePanic)
			}
			if s.checkRead != nil {
				s.checkRead(ctx)
			} else {
				s.observe(ctx)
			}
			return ctx, nil
		})
	}
	bas := newBaseAppSuiteOnDB(s.T(), s.db, s.paramDB, append([]func(*baseapp.BaseApp){wire}, opts...)...)
	baseapptestutil.RegisterCounterServer(bas.baseApp.MsgServiceRouter(), NoopCounterServerImpl{})
	s.app = bas.baseApp

	var err error
	s.txBytes, err = bas.txConfig.TxEncoder()(newTxCounter(s.T(), bas.txConfig, 0, 0))
	s.Require().NoError(err)
}

func (s *CheckStateSnapshotSuite) restoreSnapshot(opts ...func(*baseapp.BaseApp)) int64 {
	source := NewBaseAppSuiteWithSnapshots(s.T(), SnapshotsConfig{
		blocks:             2,
		snapshotInterval:   2,
		snapshotKeepRecent: 1,
		pruningOpts:        pruningtypes.NewPruningOptions(pruningtypes.PruningNothing),
	}, func(app *baseapp.BaseApp) {
		app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
			s.checkPreviousBlock(ctx)
			return sdk.BeginBlock{}, nil
		})
	}).baseApp

	snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), testutil.GetTempDir(s.T()))
	s.Require().NoError(err)
	// No InitChain: a state-syncing node gets none, so check state is still the one Init built.
	s.newApp(false, append(opts, baseapp.SetSnapshot(snapshotStore, snapshottypes.SnapshotOptions{}))...)

	snapshot := offerLatestSnapshot(s.T(), source, s.app)
	applySnapshotChunks(s.T(), source, s.app, snapshot)

	height := int64(snapshot.Height)
	s.commitStarted.Store(height)
	return height
}

func writeBlockHeight(ctx sdk.Context) {
	height := ctx.BlockHeight()
	bz := binary.BigEndian.AppendUint64(nil, uint64(height))
	for i := range snapshotTestKeys {
		key := fmt.Appendf(nil, "height-%d", i)
		ctx.KVStore(capKey1).Set(key, bz)
		ctx.TransientStore(snapshotTransientKey).Set(key, bz)
		ctx.ObjectStore(snapshotObjectKey).Set(key, height)
	}
}

// blockKey is a key only block height writes, so its first read is a cache miss.
func blockKey(height int64) []byte {
	return fmt.Appendf(nil, "block-%d", height)
}

// checkPreviousBlock records a block that does not see the previous block's write,
// which another node, without that read, would see: an app hash mismatch.
func (s *CheckStateSnapshotSuite) checkPreviousBlock(ctx sdk.Context) {
	height := ctx.BlockHeight()
	ctx.KVStore(capKey2).Set(blockKey(height), binary.BigEndian.AppendUint64(nil, uint64(height)))
	if height <= 1 {
		return
	}
	if got := ctx.KVStore(capKey2).Get(blockKey(height - 1)); got == nil {
		s.violate("block %d does not see block %d's write", height, height-1)
	}
}

// observe reads every store through a check-state context and records what a
// lock-free reader must never see.
func (s *CheckStateSnapshotSuite) observe(ctx sdk.Context) {
	var heights []int64
	it := ctx.KVStore(capKey1).Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		heights = append(heights, int64(binary.BigEndian.Uint64(it.Value())))
	}
	s.NoError(it.Close())

	transientIt := ctx.TransientStore(snapshotTransientKey).Iterator(nil, nil)
	transientDirty := transientIt.Valid()
	s.NoError(transientIt.Close())

	objectIt := ctx.ObjectStore(snapshotObjectKey).Iterator(nil, nil)
	objectDirty := objectIt.Valid()
	s.NoError(objectIt.Close())

	// Loaded after the reads: a height seen before its Commit began is uncommitted.
	committing := s.commitStarted.Load()
	s.reads.Add(1)

	if len(heights) != snapshotTestKeys {
		s.violate("kv store has %d keys, want %d", len(heights), snapshotTestKeys)
		return
	}
	for _, h := range heights {
		if h != heights[0] {
			s.violate("kv store torn across blocks: %v", heights)
			break
		}
	}
	if heights[0] > committing {
		s.violate("kv store read block %d before Commit %d began", heights[0], heights[0])
	}
	if transientDirty {
		s.violate("transient store not empty while Commit %d was the latest", committing)
	}
	if objectDirty {
		s.violate("object store not empty while Commit %d was the latest", committing)
	}
}

func (s *CheckStateSnapshotSuite) violate(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.violations) < 10 {
		s.violations = append(s.violations, fmt.Sprintf(format, args...))
	}
}

func (s *CheckStateSnapshotSuite) finalizeBlock(height int64) {
	_, err := s.app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: height})
	s.Require().NoError(err)
}

func (s *CheckStateSnapshotSuite) commitBlock(height int64) {
	s.finalizeBlock(height)
	s.commitStarted.Store(height)
	_, err := s.app.Commit()
	s.Require().NoError(err)
}

// checkTx returns the error text of the response, empty when the tx passed.
func (s *CheckStateSnapshotSuite) checkTx(typ abci.CheckTxType) func() string {
	return func() string {
		res, err := s.app.CheckTx(&abci.RequestCheckTx{Tx: s.txBytes, Type: typ})
		s.NoError(err)
		if res.IsOK() {
			return ""
		}
		return res.Log
	}
}

func (s *CheckStateSnapshotSuite) simulate() string {
	if _, _, err := s.app.Simulate(s.txBytes); err != nil {
		return err.Error()
	}
	return ""
}

func (s *CheckStateSnapshotSuite) closeApp() {
	s.Require().NoError(s.app.Close())
}

func (s *CheckStateSnapshotSuite) TestReadsDuringFinalizeAndCommit() {
	const lastHeight = 20

	testCases := []struct {
		name string
		read func()
		// unpinned readers do not go through RunTx.
		unpinned bool
	}{
		{name: "simulate", read: func() { s.Empty(s.simulate()) }},
		{name: "check tx", read: func() { s.Empty(s.checkTx(abci.CheckTxType_New)()) }},
		{name: "recheck tx", read: func() { s.Empty(s.checkTx(abci.CheckTxType_Recheck)()) }},
		{
			name:     "check state context",
			read:     func() { s.observe(s.app.NewContext(true)) },
			unpinned: true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.setup(tc.unpinned)

			stopReader := s.startReader(tc.read)
			// Deferred too: a failed assertion must not leave the reader running past the test.
			defer stopReader()

			for height := int64(2); height <= lastHeight; height++ {
				s.finalizeBlock(height)
				// Consensus leaves a gap between FinalizeBlock and Commit; make sure
				// the reader runs inside it.
				s.waitForReads(2, nil)
				s.commitStarted.Store(height)
				_, err := s.app.Commit()
				s.Require().NoError(err)
			}

			stopReader()
			s.Require().Empty(s.violations)

			s.closeApp()
			closed := s.cms.ClosedCounts()
			if !tc.unpinned {
				s.Require().Len(closed, lastHeight)
			}
			for i, count := range closed {
				s.Require().Equal(int32(1), count, "branch %d", i)
			}
		})
	}
}

// pausingKVStore holds the first read of the armed key, after it reads the old
// value, until a write of that key lands: the inter-block cache's window between
// a miss and filling the cache, widened so the test hits it every time.
type pausingKVStore struct {
	storetypes.CommitKVStore

	mu        sync.Mutex
	armed     []byte
	paused    bool
	written   chan struct{}
	markWrite func()
	timedOut  atomic.Bool
}

func (p *pausingKVStore) arm(key []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed, p.paused, p.written = key, false, make(chan struct{})
	p.markWrite = sync.OnceFunc(func() { close(p.written) })
}

func (p *pausingKVStore) isPaused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

func (p *pausingKVStore) Get(key []byte) []byte {
	value := p.CommitKVStore.Get(key)

	p.mu.Lock()
	if p.paused || !bytes.Equal(key, p.armed) {
		p.mu.Unlock()
		return value
	}
	p.paused = true
	written := p.written
	p.mu.Unlock()

	// Bounded so a reader that is never released can't hang the test.
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		p.timedOut.Store(true)
	}
	return value
}

func (p *pausingKVStore) Set(key, value []byte) {
	p.CommitKVStore.Set(key, value)

	p.mu.Lock()
	defer p.mu.Unlock()
	if bytes.Equal(key, p.armed) {
		p.markWrite()
	}
}

type pausingCacheManager struct {
	*cache.CommitKVStoreCacheManager
	store *pausingKVStore
}

func (m *pausingCacheManager) GetStoreCache(key storetypes.StoreKey, store storetypes.CommitKVStore) storetypes.CommitKVStore {
	// Only on the first load: the manager keeps a store's first cache, and the store under it, across a reload.
	if key == capKey2 && m.store.CommitKVStore == nil {
		m.store.CommitKVStore = store
		store = m.store
	}
	return m.CommitKVStoreCacheManager.GetStoreCache(key, store)
}

// Unwrap returns the IAVL store itself, as rootmulti type-asserts it.
func (m *pausingCacheManager) Unwrap(key storetypes.StoreKey) storetypes.CommitKVStore {
	store := m.CommitKVStoreCacheManager.Unwrap(key)
	if paused, ok := store.(*pausingKVStore); ok {
		return paused.CommitKVStore
	}
	return store
}

func (s *CheckStateSnapshotSuite) TestInterBlockCacheKeepsFinalizedWrites() {
	const blocks = 9

	testCases := []struct {
		name string
		// start builds the app with the cache and returns its last committed height.
		start func(withCache func(*baseapp.BaseApp)) int64
	}{
		{
			name: "after a commit",
			start: func(withCache func(*baseapp.BaseApp)) int64 {
				s.setup(false, withCache)
				return 1
			},
		},
		{
			name:  "after a state sync restore",
			start: func(withCache func(*baseapp.BaseApp)) int64 { return s.restoreSnapshot(withCache) },
		},
		{
			name: "after a restart",
			start: func(withCache func(*baseapp.BaseApp)) int64 {
				s.setup(false)
				s.closeApp()
				// Check state is the one Init built, on the stored version.
				s.openApp(false, withCache)
				return 1
			},
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			paused := &pausingKVStore{}
			committed := tc.start(baseapp.SetInterBlockCache(&pausingCacheManager{
				CommitKVStoreCacheManager: cache.NewCommitKVStoreCacheManager(cache.DefaultCommitKVStoreCacheSize),
				store:                     paused,
			}))
			s.Require().NotNil(paused.CommitKVStore, "pausing store is not under capKey2's cache")
			// Set only after arming, so the reader's first read of the pending block's key is the miss.
			var pending atomic.Int64
			s.checkRead = func(ctx sdk.Context) {
				ctx.KVStore(capKey2).Get(blockKey(pending.Load()))
				s.reads.Add(1)
			}

			// On a miss the cache reads the old value, FinalizeBlock writes the new one
			// through, then the reader fills the cache with the old one.
			stopReader := s.startReader(func() { s.Empty(s.checkTx(abci.CheckTxType_New)()) })
			defer stopReader()

			lastHeight := committed + blocks
			for height := committed + 1; height <= lastHeight; height++ {
				paused.arm(blockKey(height))
				pending.Store(height)
				// Two reads, as one may have started before pending moved. A reader that goes
				// through the cache is held in the window; one that bypasses it, as check state
				// on a committed version does, finishes both reads.
				s.waitForReads(2, paused.isPaused)
				s.commitBlock(height)
			}
			// Block lastHeight+1 checks the last write.
			stopReader()
			s.commitBlock(lastHeight + 1)

			s.Require().False(paused.timedOut.Load(), "a paused read was never released")
			s.Require().Empty(s.violations)
		})
	}
}

func (s *CheckStateSnapshotSuite) TestCheckStateBranchIsReleased() {
	commit := func() { s.commitBlock(2) }

	testCases := []struct {
		name      string
		antePanic any
		run       func() string
		expErr    string
		retire    func()
		// expClosed is the close count of each check state branch, oldest first.
		expClosed []int32
	}{
		{name: "check tx, then commit", run: s.checkTx(abci.CheckTxType_New), retire: commit, expClosed: []int32{1, 0}},
		{name: "recheck tx, then commit", run: s.checkTx(abci.CheckTxType_Recheck), retire: commit, expClosed: []int32{1, 0}},
		{name: "simulate, then commit", run: s.simulate, retire: commit, expClosed: []int32{1, 0}},
		{
			name:      "ante handler panics, then commit",
			antePanic: "ante handler failed",
			run:       s.checkTx(abci.CheckTxType_New),
			expErr:    "ante handler failed",
			retire:    commit,
			expClosed: []int32{1, 0},
		},
		{
			name:      "ante handler runs out of gas, then commit",
			antePanic: storetypes.ErrorOutOfGas{Descriptor: "ante handler"},
			run:       s.simulate,
			expErr:    "out of gas",
			retire:    commit,
			expClosed: []int32{1, 0},
		},
		{name: "check tx, then close", run: s.checkTx(abci.CheckTxType_New), retire: s.closeApp, expClosed: []int32{1}},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.antePanic = tc.antePanic

			errText := tc.run()
			if tc.expErr == "" {
				s.Require().Empty(errText)
			} else {
				s.Require().Contains(errText, tc.expErr)
			}
			s.Require().Equal([]int32{0}, s.cms.ClosedCounts())

			tc.retire()

			s.Require().Equal(tc.expClosed, s.cms.ClosedCounts())
		})
	}
}

func (s *CheckStateSnapshotSuite) TestPrepareCheckStaterKeepsItsBranchOpen() {
	testCases := []struct {
		name        string
		closeInHook bool
		// hookPanic, when set, is what the hook panics with after its read; the app then closes.
		hookPanic any
		// expClosed is the close count of each check state branch at the end, oldest first.
		expClosed []int32
	}{
		{name: "app stays open", expClosed: []int32{1, 0}},
		{name: "app closes during the hook", closeInHook: true, expClosed: []int32{1, 1}},
		// Close frees the new branch only if the panicking hook dropped its pin.
		{name: "hook panics, then app closes", hookPanic: "hook failed", expClosed: []int32{1, 1}},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()

			var closedInHook []int32
			s.prepareCheckState = func(ctx sdk.Context) {
				if tc.closeInHook {
					s.closeApp()
				}
				s.observe(ctx)
				closedInHook = s.cms.ClosedCounts()
				if tc.hookPanic != nil {
					panic(tc.hookPanic)
				}
			}

			if tc.hookPanic == nil {
				s.commitBlock(2)
			} else {
				s.Require().PanicsWithValue(tc.hookPanic, func() { s.commitBlock(2) })
				s.closeApp()
			}

			s.Require().Equal([]int32{1, 0}, closedInHook)
			s.Require().Empty(s.violations)
			s.Require().Equal(tc.expClosed, s.cms.ClosedCounts())
		})
	}
}

func (s *CheckStateSnapshotSuite) TestPrepareCheckStaterIsSkippedAfterClose() {
	s.prepareCheckState = func(sdk.Context) { s.violate("hook ran with no check state") }
	s.closeApp()

	s.app.PrepareCheckState()

	s.Require().Empty(s.violations)
}

func (s *CheckStateSnapshotSuite) TestCloseDuringInitChain() {
	app := NewBaseAppSuite(s.T(), func(app *baseapp.BaseApp) {
		app.SetInitChainer(func(sdk.Context, *abci.RequestInitChain) (*abci.ResponseInitChain, error) {
			return &abci.ResponseInitChain{}, app.Close()
		})
	}).baseApp

	_, err := app.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{}})
	s.Require().NoError(err)
}

func (s *CheckStateSnapshotSuite) TestLiveFallbackIsCounted() {
	errPruned := errors.New("version pruned")

	testCases := []struct {
		name      string
		branchErr error
		// commits is how many blocks follow InitChain, which sets check state with no version to branch.
		commits  int64
		expCount int64
	}{
		{name: "no committed version", branchErr: errPruned},
		{name: "committed version branches", commits: 2},
		{name: "branch error on every commit", branchErr: errPruned, commits: 2, expCount: 2},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.newApp(false)
			count := baseapp.CountCheckStateLiveFallbacks(s.T())
			s.cms.BranchErr = tc.branchErr

			s.initChain()
			for height := int64(1); height <= tc.commits; height++ {
				s.commitBlock(height)
			}

			s.Require().Equal(tc.expCount, count())
		})
	}
}

func (s *CheckStateSnapshotSuite) TestTxAfterClose() {
	runTx := func(mode sdk.ExecMode) func() string {
		return func() string {
			_, _, _, err := s.app.RunTx(mode, s.txBytes, nil, -1, nil, nil)
			return err.Error()
		}
	}

	nilState := func(mode sdk.ExecMode) string {
		return fmt.Sprintf("state is nil for mode %v", mode)
	}
	const appClosed = "app is closed: no check state"

	testCases := []struct {
		name string
		run  func() string
		// expPanic is set where there is no error to return: the block modes, which have
		// no state between blocks, and the check context helpers.
		expPanic string
	}{
		{name: "check tx", run: s.checkTx(abci.CheckTxType_New)},
		{name: "recheck tx", run: s.checkTx(abci.CheckTxType_Recheck)},
		{name: "simulate", run: s.simulate},
		{
			name:     "new check context",
			run:      func() string { s.app.NewContext(true); return "" },
			expPanic: appClosed,
		},
		{
			name:     "check context for tx",
			run:      func() string { s.app.GetContextForCheckTx(s.txBytes); return "" },
			expPanic: appClosed,
		},
		{name: "finalize", run: runTx(sdk.ExecModeFinalize), expPanic: nilState(sdk.ExecModeFinalize)},
		{name: "prepare proposal", run: runTx(sdk.ExecModePrepareProposal), expPanic: nilState(sdk.ExecModePrepareProposal)},
		{name: "process proposal", run: runTx(sdk.ExecModeProcessProposal), expPanic: nilState(sdk.ExecModeProcessProposal)},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			s.SetupTest()
			s.closeApp()

			if tc.expPanic != "" {
				s.Require().PanicsWithValue(tc.expPanic, func() { tc.run() })
				return
			}
			s.Require().Contains(tc.run(), "app is closed")
		})
	}
}

func (s *CheckStateSnapshotSuite) startReader(read func()) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				read()
			}
		}
	})
	// Once: callers stop the reader explicitly and again in a defer.
	return sync.OnceFunc(func() {
		close(done)
		wg.Wait()
	})
}

// held, if set, ends the wait early once it reports the reader parked.
func (s *CheckStateSnapshotSuite) waitForReads(n int64, held func() bool) {
	target := s.reads.Load() + n
	s.Require().Eventually(func() bool {
		return s.reads.Load() >= target || (held != nil && held())
	}, 10*time.Second, 50*time.Microsecond)
}
