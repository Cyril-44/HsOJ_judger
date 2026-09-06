package stream

import "testing"

func TestParseJob(t *testing.T) {
	msg := Message{ID: "1", Body: []byte(`{"id":"j1","problem_id":"p1","language":"go","source":"package main\nfunc main(){}","tests":[{"id":"t1","input":"","expected_output":""}]}`)}
	j, err := ParseJob(msg)
	if err != nil {
		t.Fatal(err)
	}
	if j.ID != "j1" || j.ProblemType == "" {
		t.Fatalf("unexpected job: %+v", j)
	}
}

func TestParseEnvelope(t *testing.T) {
	msg := Message{Body: []byte(`{"version":"1","type":"judge","job":{"id":"j1","problem_id":"p1","language":"go","source":"x","tests":[{"id":"t"}]}}`)}
	if _, err := ParseJob(msg); err != nil {
		t.Fatal(err)
	}
}
