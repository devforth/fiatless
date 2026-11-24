package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"fiatless/internal/app/chains"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/pkg/proto/tron/api"
)

const lateEVMChainID int64 = 80004

// A chain whose node cannot answer at boot is composed again once it can, and the restart that follows runs it.
func TestAChainLeftOutAtBootComposesOnceItsNodeAnswers(t *testing.T) {
	bitcoin := constants.GetBitcoinBlockchainID(models.BitcoinSignet).String()
	for _, test := range []struct {
		name, reason string
		node         func(*testing.T, http.Handler) (string, func())
	}{
		{name: "its node refuses connections", reason: "connection refused", node: refusedUntilUp},
		{name: "bitcoind is loading its block index", reason: "Loading block index", node: loadingUntilUp},
	} {
		t.Run(test.name, func(t *testing.T) {
			url, up := test.node(t, bitcoinGenesisHandler(t, signetGenesis))
			composeEnvironment(t, url)
			application := composeApp(t)
			requireComposed(t, application)
			requireOnlyFailure(t, application, "Bitcoin", test.reason)

			recomposed, _ := retryLeftOut(t, application, 20*time.Millisecond, 80*time.Millisecond)
			awaitAttempts(t, application, recomposed, 2)
			up()
			awaitRecompose(t, recomposed, "Bitcoin")

			// What the restart policy runs next: the same startup, with the node answering.
			restarted := composeApp(t)
			requireComposed(t, restarted, "Bitcoin")
			if len(restarted.ChainFailures) != 0 {
				t.Fatalf("the restart still left out %v", restarted.ChainFailures)
			}
			requireScheduled(t, restarted, []string{"canonical-bitcoin-live-" + bitcoin}, uuid.Nil.String())
		})
	}
}

// A network left out of a chain that composed is retried too, and the restart runs it beside the others.
func TestANetworkLeftOutAtBootComposesOnceItsNodeAnswers(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
	url, up := refusedUntilUp(t, evmTestHandler(t, lateEVMChainID, fixture.heads[lateEVMChainID]))
	t.Setenv(fmt.Sprintf("APP_RPC_URL_%d", lateEVMChainID), url+"/rpc-path-secret?key=query-secret")

	application := composeApp(t)
	requireComposed(t, application, "Bitcoin", evmChainName)
	requireOnlyFailure(t, application, evmChainName, fmt.Sprintf("network eip155:%d", lateEVMChainID))

	recomposed, _ := retryLeftOut(t, application, 20*time.Millisecond, 80*time.Millisecond)
	awaitAttempts(t, application, recomposed, 2)
	up()
	awaitRecompose(t, recomposed, evmChainName)

	restarted := composeApp(t)
	if len(restarted.ChainFailures) != 0 {
		t.Fatalf("the restart still left out %v", restarted.ChainFailures)
	}
	healthy, late := evmNetworkID(healthyEVMChainID), evmNetworkID(lateEVMChainID)
	want := []uuid.UUID{healthy, late}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if got := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, restarted, evmChainName)}); !slices.Equal(got, want) {
		t.Fatalf("EVM runs %v after the restart, want %v", got, want)
	}
	requireScheduled(t, restarted,
		[]string{"canonical-evm-live-" + healthy.String(), "canonical-evm-live-" + late.String()}, uuid.Nil.String())
}

// What a chain is said to wait on is what its latest attempt met, not what startup met.
func TestAWaitingChainReportsWhatItsLatestAttemptMet(t *testing.T) {
	var ready atomic.Bool
	url, up := refusedUntilUp(t, loadingNode(bitcoinGenesisHandler(t, signetGenesis), &ready))
	composeEnvironment(t, url)
	// No chain, so never retried: its reason must outlive every attempt.
	t.Setenv("EVM_DYNAMIC_NODE_PROFILES_JSON", "{")
	application := composeApp(t)
	if failures := application.ChainFailures; len(failures) != 2 ||
		failures[0].Chain != "dynamic EVM profile catalog" || failures[1].Chain != "Bitcoin" ||
		!strings.Contains(failures[1].Err.Error(), "connection refused") {
		t.Fatalf("startup left out %v, want the catalog and Bitcoin's refused node", failures)
	}

	recomposed, _ := retryLeftOut(t, application, 20*time.Millisecond, 80*time.Millisecond)
	up()
	deadline := time.Now().Add(30 * time.Second)
	for {
		failures := application.LeftOut().Failures
		if len(failures) == 2 && failures[0].Chain == "dynamic EVM profile catalog" &&
			failures[1].Chain == "Bitcoin" && strings.Contains(failures[1].Err.Error(), "Loading block index") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a chain whose node now loads its block index is still said to wait on %v", failures)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cause := context.Cause(recomposed); cause != nil {
		t.Fatalf("asked for a restart while bitcoind was loading: %v", cause)
	}
	ready.Store(true)
	awaitRecompose(t, recomposed, "Bitcoin")
}

// A node that answers for another network never composes, so it never restarts the chains that run.
func TestAChainThatNeverComposesNeverRestartsTheOthers(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, "deadbeef"))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID)
	application := composeApp(t)
	requireComposed(t, application, evmChainName)
	requireOnlyFailure(t, application, "Bitcoin", "provision")

	const first, ceiling = 10 * time.Millisecond, 40 * time.Millisecond
	recomposed, stop := retryLeftOut(t, application, first, ceiling)
	// Each attempt waits longer, up to the ceiling: a permanent failure neither spins nor drifts out of reach.
	deadline := time.Now().Add(30 * time.Second)
	for attempts := 0; attempts < 6; {
		waiting := application.LeftOut()
		if !waiting.NextAttempt.IsZero() {
			if want := min(first<<waiting.Attempts, ceiling); waiting.Backoff != want {
				t.Fatalf("after %d attempts the retry waits %s, want %s", waiting.Attempts, waiting.Backoff, want)
			}
			attempts = waiting.Attempts
		}
		if cause := context.Cause(recomposed); cause != nil {
			t.Fatalf("a chain on another network's node asked for a restart: %v", cause)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d attempts after 30s, want 6", attempts)
		}
		time.Sleep(time.Millisecond)
	}
	stop()

	failures := application.LeftOut().Failures
	if len(failures) != 1 || failures[0].Chain != "Bitcoin" || !strings.Contains(failures[0].Err.Error(), "provision") {
		t.Fatalf("still waiting on %v, want Bitcoin's provisioning alone", failures)
	}
	bitcoin := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	if checkpoints := countWhere(t, admin, "chain_sync_checkpoints", bitcoin); checkpoints != 0 {
		t.Fatalf("the attempts on another network's node wrote %d checkpoints", checkpoints)
	}
	requireComposed(t, application, evmChainName)
	healthy := evmNetworkID(healthyEVMChainID)
	requireScans(t, application, admin, fixture.heads[healthyEVMChainID], healthy)
	requireScheduled(t, application, []string{"canonical-evm-live-" + healthy.String()}, bitcoin.String())
}

// Every attempt dials Tron afresh; a client left open per attempt would hold a connection for good.
func TestALeftOutChainHoldsNoConnectionBetweenAttempts(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	counted := &countingListener{Listener: listener}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, api.UnimplementedWalletServer{})
	go func() { _ = server.Serve(counted) }()
	t.Cleanup(server.Stop)
	t.Setenv("TRON_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("TRON_NODE_ADDRESS", listener.Addr().String())
	t.Setenv("TRON_CANONICAL_ENABLED", "true")

	application := composeApp(t)
	requireComposed(t, application, "Bitcoin")
	requireOnlyFailure(t, application, "Tron", "Unimplemented")
	retry, stop := retryLeftOut(t, application, 10*time.Millisecond, 20*time.Millisecond)
	awaitAttempts(t, application, retry, 3)
	stop()

	deadline := time.Now().Add(10 * time.Second)
	for {
		accepted, open := counted.accepted.Load(), counted.open.Load()
		// Startup and three attempts each connected.
		if accepted >= 4 && open == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d connections to the Tron node are still open after the attempts", open, accepted)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A node that accepts and never answers ends its own attempt at the bound: not the retries, not another chain's.
func TestANodeThatNeverAnswersHoldsBackNothingElse(t *testing.T) {
	bound := composeAttemptTimeout
	t.Cleanup(func() { composeAttemptTimeout = bound })
	composeAttemptTimeout = 100 * time.Millisecond
	bitcoinURL, bitcoinUp := refusedUntilUp(t, bitcoinGenesisHandler(t, signetGenesis))
	composeEnvironment(t, bitcoinURL)
	reserved, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	address := reserved.Addr().String()
	_ = reserved.Close()
	t.Setenv("TRON_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("TRON_NODE_ADDRESS", address)
	t.Setenv("TRON_CANONICAL_ENABLED", "true")

	application := composeApp(t)
	requireComposed(t, application)
	if failures := application.ChainFailures; len(failures) != 2 || failures[0].Chain != "Tron" ||
		failures[1].Chain != "Bitcoin" {
		t.Fatalf("startup left out %v, want Tron and Bitcoin", failures)
	}
	retry, _ := retryLeftOut(t, application, 10*time.Millisecond, 20*time.Millisecond)
	awaitAttempts(t, application, retry, 1)

	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("listen on the reserved %s: %v", address, err)
	}
	silent := &silentTronNode{}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, silent)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	held := application.LeftOut().Attempts
	awaitAttempts(t, application, retry, held+3)
	if silent.calls.Load() < 2 {
		t.Fatalf("the silent node was asked %d times, so no attempt waited on it", silent.calls.Load())
	}
	// Tron is tried first and still hangs every attempt.
	bitcoinUp()
	awaitRecompose(t, retry, "Bitcoin")
	if cause := context.Cause(retry); strings.Contains(cause.Error(), "Tron") {
		t.Fatalf("a node that never answered counted as composed: %v", cause)
	}
}

// An attempt that composes a chain in part asks for no restart and runs nothing, so it keeps nothing open.
func TestAnAttemptThatComposesInPartKeepsNoConnectionOpen(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
	healthyURL, healthy := countedServer(t, evmTestHandler(t, healthyEVMChainID, fixture.heads[healthyEVMChainID]))
	t.Setenv(fmt.Sprintf("APP_RPC_URL_%d", healthyEVMChainID), healthyURL+"/rpc-path-secret?key=query-secret")
	// Answers for another network, so every attempt composes the healthy network alone.
	wrongURL, wrong := countedServer(t, evmTestHandler(t, healthyEVMChainID, fixture.heads[lateEVMChainID]))
	t.Setenv(fmt.Sprintf("APP_RPC_URL_%d", lateEVMChainID), wrongURL+"/rpc-path-secret?key=query-secret")

	application := composeApp(t)
	requireComposed(t, application, "Bitcoin", evmChainName)
	requireOnlyFailure(t, application, evmChainName, fmt.Sprintf("network eip155:%d", lateEVMChainID), "identity")
	// What the composed network itself holds open stays; the attempts may add nothing to it.
	node, indexer := healthy.open.Load(), fixture.indexerConns.open.Load()
	dialled, asked := healthy.accepted.Load(), fixture.indexerConns.accepted.Load()

	retry, stop := retryLeftOut(t, application, 5*time.Millisecond, 20*time.Millisecond)
	awaitAttempts(t, application, retry, 10)
	stop()
	if healthy.accepted.Load() < dialled+10 || fixture.indexerConns.accepted.Load() < asked+10 ||
		wrong.accepted.Load() < 11 {
		t.Fatalf("10 attempts dialled the healthy node %d times, its indexer %d and the wrong node %d: "+
			"an attempt did not compose the healthy network", healthy.accepted.Load()-dialled,
			fixture.indexerConns.accepted.Load()-asked, wrong.accepted.Load())
	}
	deadline := time.Now().Add(10 * time.Second)
	for healthy.open.Load() > node || fixture.indexerConns.open.Load() > indexer || wrong.open.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 attempts %d connections stay open to the healthy node (composed %d), %d to its "+
				"indexer (composed %d) and %d to the wrong node", healthy.open.Load(), node,
				fixture.indexerConns.open.Load(), indexer, wrong.open.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Startup bounds each chain as an attempt does: a node that accepts and never answers leaves out only its chain.
func TestANodeThatNeverAnswersAtBootLeavesOutOnlyItsChain(t *testing.T) {
	bound := composeAttemptTimeout
	t.Cleanup(func() { composeAttemptTimeout = bound })
	// Room for Bitcoin to compose under a loaded host; Tron waits it out at boot and in the attempt.
	composeAttemptTimeout = 3 * time.Second
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	silent := &silentTronNode{}
	server := grpc.NewServer()
	api.RegisterWalletServer(server, silent)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	t.Setenv("TRON_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("TRON_NODE_ADDRESS", listener.Addr().String())
	t.Setenv("TRON_CANONICAL_ENABLED", "true")
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}

	type boot struct {
		application *App
		err         error
	}
	booted := make(chan boot, 1)
	go func() {
		application, err := New(context.Background(), cfg)
		booted <- boot{application, err}
	}()
	var application *App
	select {
	case result := <-booted:
		if result.err != nil {
			t.Fatalf("app.New: %v", result.err)
		}
		application = result.application
	case <-time.After(30 * time.Second):
		t.Fatalf("app.New has not returned after 30s on a Tron node that never answers (%d calls)",
			silent.calls.Load())
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	requireComposed(t, application, "Bitcoin")
	requireOnlyFailure(t, application, "Tron")
	// The cause, not its words: which side of gRPC reports the cancellation decides the text.
	if cause := application.ChainFailures[0].Err; status.Code(cause) != codes.DeadlineExceeded &&
		!errors.Is(cause, context.DeadlineExceeded) {
		t.Fatalf("Tron was left out for %v, want its deadline", cause)
	}
	if silent.calls.Load() == 0 {
		t.Fatal("startup never asked the silent node, so nothing waited on it")
	}

	asked := silent.calls.Load()
	retry, stop := retryLeftOut(t, application, 10*time.Millisecond, 20*time.Millisecond)
	awaitAttempts(t, application, retry, 1)
	stop()
	if silent.calls.Load() <= asked {
		t.Fatal("the retry never tried Tron again")
	}
	bitcoin := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	requireScheduled(t, application, []string{"canonical-bitcoin-live-" + bitcoin.String()},
		constants.GetTronBlockchainID(models.TronTestnetNile).String())
}

// Wherever its node stops answering, a network costs one read's bound and is left out alone, at boot and in each
// attempt; the others compose and run.
func TestANodeThatStopsAnsweringMidCompositionLeavesOutOnlyItsNetwork(t *testing.T) {
	chainBound, readBound := composeAttemptTimeout, scan.ProvisionReadTimeout
	t.Cleanup(func() { composeAttemptTimeout, scan.ProvisionReadTimeout = chainBound, readBound })
	composeAttemptTimeout, scan.ProvisionReadTimeout = 20*time.Second, 2*time.Second
	// A healthy composition asks the network's node 14 times; the first is Init's preflight, bounded on its own.
	for answers := int64(1); answers < 14; answers++ {
		t.Run(fmt.Sprintf("its node after %d answers", answers), func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
			url, asked, answer := stopsAnsweringAfter(t,
				evmTestHandler(t, lateEVMChainID, fixture.heads[lateEVMChainID]), answers)
			t.Setenv(fmt.Sprintf("APP_RPC_URL_%d", lateEVMChainID), url+"/rpc-path-secret?key=query-secret")
			requireOnlyTheStuckNetworkLeftOut(t, asked, answers, answer)
		})
	}
	t.Run("its indexer", func(t *testing.T) {
		admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
		fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, lateEVMChainID)
		url, asked, answer := stopsAnsweringAfter(t, evmTestIndexerHandler(t), 0)
		profiles := os.Getenv("EVM_DYNAMIC_INDEXER_PROFILES_JSON")
		profile := fmt.Sprintf(`"id":"app-indexer-%d","environment":"testnet","provider":"etherscan_v2","base_url":`,
			lateEVMChainID)
		if !strings.Contains(profiles, profile+fmt.Sprintf("%q", fixture.indexer)) {
			t.Fatalf("no indexer profile for eip155:%d in %s", lateEVMChainID, profiles)
		}
		t.Setenv("EVM_DYNAMIC_INDEXER_PROFILES_JSON", strings.Replace(profiles,
			profile+fmt.Sprintf("%q", fixture.indexer), profile+fmt.Sprintf("%q", url), 1))
		requireOnlyTheStuckNetworkLeftOut(t, asked, 0, answer)
	})
}

func requireOnlyTheStuckNetworkLeftOut(t *testing.T, asked *atomic.Int64, answers int64, answer func()) {
	t.Helper()
	started := time.Now()
	application := composeApp(t)
	if took := time.Since(started); took > composeAttemptTimeout/2 {
		t.Fatalf("startup took %s on one stuck network", took.Round(time.Millisecond))
	}
	if asked.Load() <= answers {
		t.Fatalf("composition asked %d times, so it never met the stop after %d answers", asked.Load(), answers)
	}
	requireComposed(t, application, "Bitcoin", evmChainName)
	requireOnlyFailure(t, application, evmChainName, fmt.Sprintf("network eip155:%d", lateEVMChainID))
	answer()
	retry, _ := retryLeftOut(t, application, 10*time.Millisecond, 20*time.Millisecond)
	awaitRecompose(t, retry, evmChainName)
	requireScheduled(t, application, []string{"canonical-evm-live-" + evmNetworkID(healthyEVMChainID).String()},
		evmNetworkID(lateEVMChainID).String())
}

// A plain HTTP/1.1 node that serves the first answers requests, then holds each later one until its caller gives up
// or answer is called.
func stopsAnsweringAfter(t *testing.T, handler http.Handler, answers int64) (string, *atomic.Int64, func()) {
	t.Helper()
	asked := &atomic.Int64{}
	answering := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read whole, so the server sees the caller hang up.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if asked.Add(1) > answers {
			select {
			case <-r.Context().Done():
				return
			case <-answering:
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(node.Close)
	answer := sync.OnceFunc(func() { close(answering) })
	t.Cleanup(answer)
	return node.URL, asked, answer
}

type silentTronNode struct {
	api.UnimplementedWalletServer
	calls atomic.Int64
}

func (n *silentTronNode) GetNowBlock2(ctx context.Context, _ *api.EmptyMessage) (*api.BlockExtention, error) {
	n.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (n *silentTronNode) GetBlockByNum2(ctx context.Context, _ *api.NumberMessage) (*api.BlockExtention, error) {
	n.calls.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

// Runs the retry as main does; the context ends with ErrRecompose once a left-out chain composes.
func retryLeftOut(t *testing.T, application *App, first, ceiling time.Duration) (context.Context, func()) {
	t.Helper()
	ctx, recompose := context.WithCancelCause(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		application.RetryLeftOutChains(ctx, first, ceiling, recompose)
	}()
	stop := sync.OnceFunc(func() {
		recompose(nil)
		<-done
	})
	t.Cleanup(stop)
	return ctx, stop
}

// Fails as soon as the retry ends: nothing the callers left out can compose yet.
func awaitAttempts(t *testing.T, application *App, retry context.Context, attempts int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for application.LeftOut().Attempts < attempts {
		if cause := context.Cause(retry); cause != nil {
			t.Fatalf("the retry ended after %d attempts while nothing could compose: %v",
				application.LeftOut().Attempts, cause)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d composition attempts after 30s, want %d", application.LeftOut().Attempts, attempts)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func awaitRecompose(t *testing.T, recomposed context.Context, chain string) {
	t.Helper()
	select {
	case <-recomposed.Done():
	case <-time.After(30 * time.Second):
		t.Fatalf("%s was not composed again within 30s of its node answering", chain)
	}
	if cause := context.Cause(recomposed); !errors.Is(cause, ErrRecompose) || !strings.Contains(cause.Error(), chain) {
		t.Fatalf("the retry ended with %v, want ErrRecompose naming %s", cause, chain)
	}
}

// Closed until up: dialling it is refused, as a node that has not started yet. The port stays bound and not listening
// until then, so no other server on the host takes it; a reservation closed at once was handed out again and answered.
func refusedUntilUp(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("open a socket: %v", err)
	}
	reserved := os.NewFile(uintptr(fd), "the node's reserved port")
	t.Cleanup(func() { _ = reserved.Close() })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("read the reserved port: %v", err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", bound.(*syscall.SockaddrInet4).Port)
	return "http://" + address, func() {
		if err := syscall.Listen(fd, syscall.SOMAXCONN); err != nil {
			t.Fatalf("listen on the reserved %s: %v", address, err)
		}
		listener, err := net.FileListener(reserved)
		if err != nil {
			t.Fatalf("serve on the reserved %s: %v", address, err)
		}
		node := httptest.NewUnstartedServer(handler)
		_ = node.Listener.Close()
		node.Listener = listener
		node.Start()
		t.Cleanup(node.Close)
	}
}

func loadingUntilUp(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	var ready atomic.Bool
	node := httptest.NewServer(loadingNode(handler, &ready))
	t.Cleanup(node.Close)
	return node.URL, func() { ready.Store(true) }
}

// Answers as bitcoind does while it loads its block index: error -28 over HTTP 500.
func loadingNode(handler http.Handler, ready *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ready.Load() {
			handler.ServeHTTP(w, r)
			return
		}
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": nil, "id": request.ID,
			"error": map[string]any{"code": -28, "message": "Loading block index..."},
		})
	})
}

func countedServer(t *testing.T, handler http.Handler) (string, *countingListener) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	counted := &countingListener{Listener: listener}
	server := httptest.NewUnstartedServer(handler)
	_ = server.Listener.Close()
	server.Listener = counted
	server.Start()
	t.Cleanup(server.Close)
	return server.URL, counted
}

type countingListener struct {
	net.Listener
	accepted, open atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	l.open.Add(1)
	return &countedConn{Conn: conn, open: &l.open}, nil
}

type countedConn struct {
	net.Conn
	open   *atomic.Int64
	closed sync.Once
}

func (c *countedConn) Close() error {
	c.closed.Do(func() { c.open.Add(-1) })
	return c.Conn.Close()
}
