package endpoint

import "testing"

func TestCondition_evaluateWithoutValue(t *testing.T) {
	notJSON := &Result{HTTPStatus: 200, Body: []byte("<html>error</html>")}
	noResponse := &Result{}
	for _, tt := range []struct {
		condition Condition
		result    *Result
	}{
		{"[BODY].errors < 1", notJSON},
		{"[BODY].errors <= 0", noResponse},
		{"[STATUS] < 300", noResponse},
		{"[STATUS] <= 299", noResponse},
	} {
		if tt.condition.evaluate(tt.result, false, false, nil) {
			t.Errorf("%s should have failed", tt.condition)
		}
	}
}

func TestCondition_evaluateWithZeroValue(t *testing.T) {
	// e.g. an SSH command that exited with 0
	connected := &Result{Connected: true}
	for _, condition := range []Condition{
		"[STATUS] < 1",
		"[STATUS] <= 0",
		"[STATUS] < 2",
		"[RESPONSE_TIME] >= 0ms",
		"[RESPONSE_TIME] <= 0h",
		"[CERTIFICATE_EXPIRATION] >= 0m",
	} {
		if !condition.evaluate(connected, false, false, nil) {
			t.Errorf("%s should have succeeded", condition)
		}
	}
}
