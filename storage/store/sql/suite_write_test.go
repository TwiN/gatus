package sql

import (
	"strings"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/config/suite"
	"github.com/TwiN/gatus/v5/storage"
)

func TestStore_InsertSuiteResultRollsBackOnEndpointWriteFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{
			name: "endpoint creation",
			trigger: `CREATE TRIGGER reject_suite_write BEFORE INSERT ON endpoints
				WHEN NEW.endpoint_name = 'second'
				BEGIN SELECT RAISE(ABORT, 'injected suite write failure'); END`,
		},
		{
			name: "endpoint result",
			trigger: `CREATE TRIGGER reject_suite_write BEFORE INSERT ON endpoint_results
				WHEN NEW.endpoint_id = (SELECT endpoint_id FROM endpoints WHERE endpoint_name = 'second')
				BEGIN SELECT RAISE(ABORT, 'injected suite write failure'); END`,
		},
		{
			name: "condition result",
			trigger: `CREATE TRIGGER reject_suite_write BEFORE INSERT ON endpoint_result_conditions
				WHEN NEW.condition = 'second condition'
				BEGIN SELECT RAISE(ABORT, 'injected suite write failure'); END`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, err := NewStore("sqlite", t.TempDir()+"/suite.db", false, storage.DefaultMaximumNumberOfResults, storage.DefaultMaximumNumberOfEvents)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			su := &suite.Suite{Name: "suite", Group: "group"}
			timestamp := time.Now().UTC()
			first := &endpoint.Result{Name: "first", Success: true, Timestamp: timestamp,
				ConditionResults: []*endpoint.ConditionResult{{Condition: "first condition", Success: true}}}
			second := &endpoint.Result{Name: "second", Success: true, Timestamp: timestamp,
				ConditionResults: []*endpoint.ConditionResult{{Condition: "second condition", Success: true}}}
			previous := &suite.Result{Success: true, Timestamp: timestamp, EndpointResults: []*endpoint.Result{first}}
			if err := s.InsertSuiteResult(su, previous); err != nil {
				t.Fatal(err)
			}

			if _, err := s.db.Exec(tc.trigger); err != nil {
				t.Fatal(err)
			}
			result := &suite.Result{Success: true, Timestamp: timestamp.Add(time.Second), EndpointResults: []*endpoint.Result{first, second}}
			if err := s.InsertSuiteResult(su, result); err == nil || !strings.Contains(err.Error(), "injected suite write failure") {
				t.Errorf("expected the endpoint write failure, got %v", err)
			}
			status, err := s.GetSuiteStatusByKey(su.Key(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(status.Results) != 1 || len(status.Results[0].EndpointResults) != 1 || !status.Results[0].Timestamp.Equal(previous.Timestamp) {
				t.Errorf("failed insertion changed existing suite history: got %d suite results", len(status.Results))
			}
			// Check that no endpoint, endpoint result or condition row was left behind.
			for _, table := range []string{"endpoints", "endpoint_results", "endpoint_result_conditions"} {
				var count int
				if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != 1 {
					t.Errorf("expected only the previous row in %s, got %d", table, count)
				}
			}

			if _, err := s.db.Exec("DROP TRIGGER reject_suite_write"); err != nil {
				t.Fatal(err)
			}
			if err := s.InsertSuiteResult(su, result); err != nil {
				t.Fatalf("retry after removing trigger: %v", err)
			}
			status, err = s.GetSuiteStatusByKey(su.Key(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(status.Results) != 2 {
				t.Fatalf("expected two suite results after retry, got %d", len(status.Results))
			}
			latest := status.Results[1]
			if len(latest.EndpointResults) != 2 || latest.EndpointResults[0].Name != first.Name || latest.EndpointResults[1].Name != second.Name {
				t.Fatalf("expected both endpoint results in order after retry, got %+v", latest.EndpointResults)
			}
			for i, stored := range latest.EndpointResults {
				if len(stored.ConditionResults) != 1 || stored.ConditionResults[0].Condition != result.EndpointResults[i].ConditionResults[0].Condition {
					t.Errorf("bad condition results after retry for endpoint %q: %+v", stored.Name, stored.ConditionResults)
				}
			}
		})
	}
}
