package state

import (
	"fmt"
	"sync"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"go.opentelemetry.io/otel"
	otelattr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/baseapp/config"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

var tracer = otel.Tracer("cosmos-sdk/baseapp")

type Manager struct {
	// volatile states:
	//
	// - checkState is rebuilt whenever the committed version changes and cleared on Close.
	// It branches the last committed version.
	// - finalizeBlockState is set on InitChain and FinalizeBlock and set to nil
	// on Commit.
	//
	// - checkState: Used for CheckTx, which is set based on the previous block's
	// state. This state is never committed.
	//
	// - prepareProposalState: Used for PrepareProposal, which is set based on the
	// previous block's state. This state is never committed. In case of multiple
	// consensus rounds, the state is always reset to the previous block's state.
	//
	// - processProposalState: Used for ProcessProposal, which is set based on the
	// the previous block's state. This state is never committed. In case of
	// multiple rounds, the state is always reset to the previous block's state.
	//
	// - finalizeBlockState: Used for FinalizeBlock, which is set based on the
	// previous block's state. This state is committed.
	checkState           *State
	prepareProposalState *State
	processProposalState *State
	finalizeBlockState   *State
	stateMut             sync.RWMutex

	gasConfig config.GasConfig
}

func NewManager(gasConfig config.GasConfig) *Manager {
	return &Manager{
		gasConfig: gasConfig,
	}
}

func (mgr *Manager) GetState(mode sdk.ExecMode) *State {
	mgr.stateMut.RLock()
	defer mgr.stateMut.RUnlock()

	return mgr.stateFor(mode)
}

// PinState returns the state for mode and a func the caller must call exactly
// once when it is done reading; the state's store stays open until then, even
// if the state is replaced in between.
func (mgr *Manager) PinState(mode sdk.ExecMode) (*State, func()) {
	mgr.stateMut.RLock()
	defer mgr.stateMut.RUnlock()

	st := mgr.stateFor(mode)
	if st == nil || st.release == nil {
		return st, func() {}
	}
	// A state is detached under the write lock before the Manager drops its pin,
	// so a state still reachable here has a pin count of at least 1.
	st.pins.Add(1)
	return st, st.unpin
}

func (mgr *Manager) stateFor(mode sdk.ExecMode) *State {
	switch mode {
	case sdk.ExecModeFinalize:
		return mgr.finalizeBlockState

	case sdk.ExecModePrepareProposal:
		return mgr.prepareProposalState

	case sdk.ExecModeProcessProposal:
		return mgr.processProposalState

	default:
		return mgr.checkState
	}
}

// SetState sets the BaseApp's state for the corresponding mode with a branched
// multi-store (i.e. a CacheMultiStore) and a new Context with the same
// multi-store branch, and provided header.
//
// Check state branches the last committed version instead of the live stores:
// it is read without a lock while FinalizeBlock writes the next block into them.
func (mgr *Manager) SetState(
	mode sdk.ExecMode,
	unbranchedStore storetypes.CommitMultiStore,
	h cmtproto.Header,
	logger log.Logger,
	streamingManager storetypes.StreamingManager,
) {
	var (
		ms        storetypes.CacheMultiStore
		release   func()
		branchErr error
	)
	if mode == sdk.ExecModeCheck {
		ms, release, branchErr = branchCommitted(unbranchedStore, logger)
	} else {
		ms = unbranchedStore.CacheMultiStore()
	}
	headerInfo := header.Info{
		Height:  h.Height,
		Time:    h.Time,
		ChainID: h.ChainID,
		AppHash: h.AppHash,
	}
	baseState := NewState(
		sdk.NewContext(ms, h, false, logger).
			WithStreamingManager(streamingManager).
			WithHeaderInfo(headerInfo),
		ms,
	)
	baseState.release = release
	baseState.branchErr = branchErr

	if mode == sdk.ExecModeCheck {
		baseState.SetContext(baseState.Context().WithIsCheckTx(true).WithMinGasPrices(mgr.gasConfig.MinGasPrices))
		mgr.replaceCheckState(baseState)
		return
	}

	mgr.stateMut.Lock()
	defer mgr.stateMut.Unlock()

	switch mode {
	case sdk.ExecModePrepareProposal:
		mgr.prepareProposalState = baseState

	case sdk.ExecModeProcessProposal:
		mgr.processProposalState = baseState

	case sdk.ExecModeFinalize:
		// add tracing span instrumentation here when the context is initialized for the block
		baseState.ctx, baseState.span = baseState.ctx.StartSpan(tracer, "Block",
			trace.WithAttributes(
				otelattr.Int64("height", h.Height),
				otelattr.Int64("time_unix_nano", h.Time.UnixNano()),
			),
		)
		mgr.finalizeBlockState = baseState

	default:
		panic(fmt.Sprintf("invalid runTxMode for setState: %d", mode))
	}
}

// replaceCheckState drops the Manager's pin on the old check state after the
// unlock: closing a store must not block readers.
func (mgr *Manager) replaceCheckState(st *State) {
	mgr.stateMut.Lock()
	retired := mgr.checkState
	mgr.checkState = st
	mgr.stateMut.Unlock()

	if retired != nil {
		retired.unpin()
	}
}

func (mgr *Manager) ClearState(mode sdk.ExecMode) {
	if mode == sdk.ExecModeCheck {
		mgr.replaceCheckState(nil)
		return
	}

	mgr.stateMut.Lock()
	defer mgr.stateMut.Unlock()

	switch mode {
	case sdk.ExecModePrepareProposal:
		mgr.prepareProposalState = nil

	case sdk.ExecModeProcessProposal:
		mgr.processProposalState = nil

	case sdk.ExecModeFinalize:
		// complete tracing span instrumentation here when the context is cleared for the block
		if mgr.finalizeBlockState != nil {
			mgr.finalizeBlockState.span.End()
		}
		mgr.finalizeBlockState = nil

	default:
		panic(fmt.Sprintf("invalid runTxMode for clearState: %d", mode))
	}
}
