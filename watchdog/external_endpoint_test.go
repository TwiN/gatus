package watchdog

import (
	"context"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/config"
	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/endpoint/heartbeat"
	"github.com/TwiN/gatus/v5/config/maintenance"
	"github.com/TwiN/gatus/v5/storage"
	"github.com/TwiN/gatus/v5/storage/store"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
	"golang.org/x/sync/semaphore"
)

func TestExecuteExternalEndpointHeartbeat(t *testing.T) {
	ctx = context.Background()
	monitoringSemaphore = semaphore.NewWeighted(1)
	cfg := &config.Config{Maintenance: maintenance.GetDefaultConfig()}
	for _, storageType := range []storage.Type{storage.TypeMemory, storage.TypeSQLite} {
		t.Run(string(storageType), func(t *testing.T) {
			storageConfig := &storage.Config{Type: storageType, MaximumNumberOfResults: 10, MaximumNumberOfEvents: 10}
			if storageType == storage.TypeSQLite {
				storageConfig.Path = ":memory:"
			}
			if err := store.Initialize(storageConfig); err != nil {
				t.Fatal(err)
			}
			defer store.Get().Close()
			ee := &endpoint.ExternalEndpoint{Name: "heartbeat", Token: "token", Heartbeat: heartbeat.Config{Interval: time.Hour}}
			assertNumberOfResults := func(expected int) {
				t.Helper()
				status, err := store.Get().GetEndpointStatusByKey(ee.Key(), paging.NewEndpointStatusParams().WithResults(1, 10))
				if err != nil {
					t.Fatal(err)
				}
				if len(status.Results) != expected {
					t.Errorf("expected %d results, got %d", expected, len(status.Results))
				}
			}
			executeExternalEndpointHeartbeat(ee, cfg, nil)
			assertNumberOfResults(1)
			// The failure above was created by Gatus, so it must not count as a received result
			executeExternalEndpointHeartbeat(ee, cfg, nil)
			assertNumberOfResults(2)
			// A result pushed after the last failure does count
			time.Sleep(10 * time.Millisecond)
			if err := store.Get().InsertEndpointResult(ee.ToEndpoint(), &endpoint.Result{Timestamp: time.Now(), Success: true}); err != nil {
				t.Fatal(err)
			}
			executeExternalEndpointHeartbeat(ee, cfg, nil)
			assertNumberOfResults(3)
		})
	}
}
