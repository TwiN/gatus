package sql

import (
	"fmt"
	"testing"
	"time"

	"github.com/TwiN/gatus/v5/config/endpoint"
	"github.com/TwiN/gatus/v5/storage"
	"github.com/TwiN/gatus/v5/storage/store/common/paging"
)

func TestStore_EndpointResultPagePreservesOrderAndConditions(t *testing.T) {
	t.Parallel()
	for _, caching := range []bool{false, true} {
		t.Run(fmt.Sprintf("caching=%t", caching), func(t *testing.T) {
			t.Parallel()
			s, err := NewStore("sqlite", t.TempDir()+"/results.db", caching, storage.DefaultMaximumNumberOfResults, storage.DefaultMaximumNumberOfEvents)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			ep := &endpoint.Endpoint{Name: "test", Group: "group"}
			start := time.Now().UTC()
			for i := 0; i < 5; i++ {
				result := &endpoint.Result{Timestamp: start.Add(time.Duration(i) * time.Second), Duration: time.Duration(i+1) * time.Millisecond, Success: true}
				if i != 3 { // One result deliberately has no condition results.
					result.ConditionResults = []*endpoint.ConditionResult{{Condition: fmt.Sprintf("condition-%d-a", i), Success: true}, {Condition: fmt.Sprintf("condition-%d-b", i), Success: false}}
				}
				if err := s.InsertEndpointResult(ep, result); err != nil {
					t.Fatal(err)
				}
			}
			for i, indices := range [][]int{{3, 4}, {1, 2}, {0}, nil} {
				params := paging.NewEndpointStatusParams().WithResults(i+1, 2)
				status, err := s.GetEndpointStatusByKey(ep.Key(), params)
				if err != nil {
					t.Fatal(err)
				}
				statuses, err := s.GetAllEndpointStatuses(params)
				if err != nil || len(statuses) != 1 {
					t.Fatalf("expected one endpoint status: %v", err)
				}
				for _, got := range []*endpoint.Status{status, statuses[0]} {
					if got.Key != ep.Key() || len(got.Results) != len(indices) {
						t.Fatalf("page %d: unexpected key or result count: %s (%d)", i+1, got.Key, len(got.Results))
					}
					for j, index := range indices {
						r := got.Results[j]
						if !r.Timestamp.Equal(start.Add(time.Duration(index)*time.Second)) || r.Duration != time.Duration(index+1)*time.Millisecond {
							t.Fatalf("page %d result %d: unexpected result order or duration", i+1, j)
						}
						if index == 3 {
							if len(r.ConditionResults) != 0 {
								t.Fatalf("result %d: unexpected conditions", index)
							}
							continue
						}
						if len(r.ConditionResults) != 2 || r.ConditionResults[0].Condition != fmt.Sprintf("condition-%d-a", index) || !r.ConditionResults[0].Success || r.ConditionResults[1].Condition != fmt.Sprintf("condition-%d-b", index) || r.ConditionResults[1].Success {
							t.Fatalf("result %d: wrong condition association or order", index)
						}
					}
				}
			}
		})
	}
}
