package publicapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// Its transactions list answers when released, or as the read's context ends.
type slowStore struct {
	fakePublicAPIStore
	asked, release chan struct{}
}

func (s *slowStore) ListTransactions(ctx context.Context, _ repositories.TransactionListQuery) ([]repositories.ExternalTransactionRecord, error) {
	s.asked <- struct{}{}
	select {
	case <-s.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func merchantAPI(t *testing.T, store Store) func(http.ResponseWriter) {
	router := routes.NewRouter()
	newTestHandler(store).Register(router)
	return func(w http.ResponseWriter) {
		router.ServeHTTP(w, withPublicAPIPrincipal(t, httptest.NewRequest(http.MethodGet, "/api/v1/transactions", nil)))
	}
}

// The cap is on the reads the store runs; the ones past it wait for a turn, and one deadline ends both alike.
func TestAReadWaitsItsTurnAndAnswers503AtItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowStore{asked: make(chan struct{}, 100), release: make(chan struct{})}
		read := merchantAPI(t, store)
		began := time.Now()
		var reads sync.WaitGroup
		answers := make([]*httptest.ResponseRecorder, readsAtOnce+5)
		for index := range answers {
			answers[index] = httptest.NewRecorder()
			reads.Go(func() { read(answers[index]) })
		}
		synctest.Wait()
		if running := len(store.asked); running != readsAtOnce {
			t.Fatalf("%d of %d reads run at once, want %d", running, len(answers), readsAtOnce)
		}
		// Two answer, and two that waited run.
		store.release <- struct{}{}
		store.release <- struct{}{}
		synctest.Wait()
		if ran := len(store.asked); ran != readsAtOnce+2 {
			t.Fatalf("%d reads ran after two answered, want %d", ran, readsAtOnce+2)
		}
		reads.Wait()
		if took := time.Since(began); took != readDeadline {
			t.Fatalf("the reads ended after %s, want %s", took, readDeadline)
		}
		answered := 0
		for _, response := range answers {
			if response.Code == http.StatusOK {
				answered++
				continue
			}
			assertCodedError(t, response, http.StatusServiceUnavailable, "service_unavailable", "public-api-test")
		}
		if answered != 2 {
			t.Fatalf("%d reads answered, want the 2 released", answered)
		}
		close(store.release)
		response := httptest.NewRecorder()
		if read(response); response.Code != http.StatusOK {
			t.Fatalf("a read after the cut ones = %d %s, want its turn", response.Code, response.Body)
		}
	})
}

// A client that takes nothing of its answer until taken closes.
type stalledClient struct {
	*httptest.ResponseRecorder
	taken chan struct{}
}

func (c stalledClient) Write(body []byte) (int, error) {
	<-c.taken
	return c.ResponseRecorder.Write(body)
}

func TestAClientThatTakesItsAnswerSlowlyHoldsNoTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowStore{asked: make(chan struct{}, 100), release: make(chan struct{})}
		close(store.release)
		read := merchantAPI(t, store)
		taken := make(chan struct{})
		var stalled sync.WaitGroup
		for range readsAtOnce {
			stalled.Go(func() { read(stalledClient{httptest.NewRecorder(), taken}) })
		}
		synctest.Wait()
		response := httptest.NewRecorder()
		if read(response); response.Code != http.StatusOK {
			t.Fatalf("a read beside %d stalled clients = %d %s", readsAtOnce, response.Code, response.Body)
		}
		close(taken)
		stalled.Wait()
	})
}

// The api's lanes share its connections with the merchant API: every read stuck in the database leaves the lanes theirs.
func TestReadsStuckInTheDatabaseLeaveTheLanesTheirConnections(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// The api's pool (internal/db).
	const connections = 25
	pool.SetMaxOpenConns(connections)
	read := merchantAPI(t, repositoriestest.NewExternalStore(t, db))
	ctx, abandon := context.WithCancel(t.Context())
	var reads sync.WaitGroup
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`LOCK TABLE chain_transactions IN ACCESS EXCLUSIVE MODE`).Error; err != nil {
			return err
		}
		for range 3 * connections {
			reads.Go(func() { read(httptest.NewRecorder()) })
		}
		var stuck int64
		for deadline := time.Now().Add(10 * time.Second); stuck < readsAtOnce && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if err := tx.Raw(`SELECT count(*) FROM pg_locks WHERE relation = 'chain_transactions'::regclass AND NOT granted`).
				Row().Scan(&stuck); err != nil {
				return err
			}
		}
		if inUse := pool.Stats().InUse; stuck != readsAtOnce || inUse != readsAtOnce+1 {
			t.Errorf("%d reads stuck and %d connections in use, want %d and one more", stuck, inUse, readsAtOnce)
		}
		lane, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return db.WithContext(lane).Exec(`SELECT count(*) FROM deposit_wallets`).Error
	}); err != nil {
		t.Errorf("a lane's statement beside %d stuck reads: %v", 3*connections, err)
	}
	abandon()
	reads.Wait()
}
