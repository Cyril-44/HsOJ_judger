package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cyril/HsOJ_judger/internal/executor"
	"github.com/cyril/HsOJ_judger/internal/judge"
	"github.com/cyril/HsOJ_judger/internal/object"
	"github.com/cyril/HsOJ_judger/internal/stream"
)

func TestProcessPublishesThenAcks(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &fakeConsumer{messages: []stream.Message{message}}
	publisher := &fakePublisher{}
	worker := testWorker(t, consumer, publisher)
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(consumer.acked) != 1 || len(consumer.acked) != len(publisher.results) {
		t.Fatalf("acked=%v results=%d", consumer.acked, len(publisher.results))
	}
	if publisher.results[0].Verdict != judge.VerdictAccepted {
		t.Fatalf("result=%+v", publisher.results[0])
	}
	if err := publisher.results[0].Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestProcessAdminTerminationBeforeExecutionPublishesEmptySystemError(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	publisher := &fakePublisher{}
	worker := testWorker(t, consumer, publisher)
	worker.TerminationLookup = func(context.Context, string) (bool, error) { return true, nil }
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(publisher.results) != 1 || len(consumer.acked) != 1 {
		t.Fatalf("results=%d acked=%v", len(publisher.results), consumer.acked)
	}
	result := publisher.results[0]
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	if result.JobID != job.JobID || result.RunID != job.RunID || result.Attempt != job.Attempt ||
		result.SubmissionID != job.SubmissionID || result.ProblemID != job.ProblemID ||
		result.Verdict != judge.VerdictSystemError || result.Message != "terminated by admin" ||
		result.CaseCount != 0 || len(result.CaseResults) != 0 || result.CompileFile != nil {
		t.Fatalf("unexpected termination result: %+v", result)
	}
}

func TestProcessTerminationLookupErrorLeavesJobUnacked(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	publisher := &fakePublisher{}
	worker := testWorker(t, consumer, publisher)
	worker.TerminationLookup = func(context.Context, string) (bool, error) { return false, errors.New("redis unavailable") }
	if err := worker.Process(context.Background(), message); err == nil {
		t.Fatal("expected lookup failure")
	}
	if len(publisher.results) != 0 || len(consumer.acked) != 0 {
		t.Fatalf("results=%d acked=%v", len(publisher.results), consumer.acked)
	}
}

func TestProcessAdminTerminationCancelsRunningExecution(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	publisher := &fakePublisher{}
	worker := testWorker(t, consumer, publisher)
	started := make(chan struct{})
	registry := executor.NewRegistry()
	if err := registry.Register(waitForCancellationExecutor{started: started}); err != nil {
		t.Fatal(err)
	}
	worker.Service.Executors = registry
	checks := 0
	worker.TerminationLookup = func(context.Context, string) (bool, error) {
		checks++
		return checks > 1, nil
	}
	done := make(chan error, 1)
	go func() { done <- worker.Process(context.Background(), message) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("execution did not start")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execution was not canceled after termination marker appeared")
	}
	if len(publisher.results) != 1 || publisher.results[0].Message != "terminated by admin" || len(consumer.acked) != 1 {
		t.Fatalf("results=%+v acked=%v", publisher.results, consumer.acked)
	}
}

func TestRunFreezePausesIntakeAndResumes(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &freezeTestConsumer{messages: make(chan stream.Message, 2), acked: make(chan string, 2), received: make(chan struct{}, 4)}
	publisher := &freezeTestPublisher{results: make(chan judge.JobResult, 2)}
	var frozen atomic.Bool
	worker := testWorker(t, consumer, publisher)
	worker.FreezeLookup = func(context.Context) (bool, error) { return frozen.Load(), nil }
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	frozen.Store(true)
	go func() { done <- worker.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	select {
	case consumer.messages <- message:
	default:
	}
	select {
	case <-consumer.received:
		t.Fatal("worker took intake while frozen")
	case <-time.After(100 * time.Millisecond):
	}
	frozen.Store(false)
	select {
	case <-consumer.received:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not resume intake")
	}
	select {
	case <-consumer.acked:
	case <-time.After(3 * time.Second):
		t.Fatal("resumed job was not acknowledged")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not stop")
	}
}

func TestRunFrozenPollingIsBounded(t *testing.T) {
	consumer := &freezeTestConsumer{messages: make(chan stream.Message), acked: make(chan string), received: make(chan struct{}, 1)}
	worker := testWorker(t, consumer, &freezeTestPublisher{results: make(chan judge.JobResult, 1)})
	var checks atomic.Int32
	worker.FreezeLookup = func(context.Context) (bool, error) { checks.Add(1); return true, nil }
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	time.Sleep(1250 * time.Millisecond)
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
	if got := checks.Load(); got > 3 {
		t.Fatalf("freeze lookup spun while frozen: %d checks in 1.25s", got)
	}
	select {
	case <-consumer.received:
		t.Fatal("worker took intake while frozen")
	default:
	}
}

func TestRunFreezeInterruptsActiveJobWithoutResultOrAck(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &freezeTestConsumer{messages: make(chan stream.Message, 2), acked: make(chan string, 2), received: make(chan struct{}, 4)}
	publisher := &freezeTestPublisher{results: make(chan judge.JobResult, 2)}
	var frozen atomic.Bool
	started := make(chan struct{}, 2)
	canceled := make(chan struct{}, 1)
	var executions atomic.Int32
	registry := executor.NewRegistry()
	if err := registry.Register(freezeProbeExecutor{executions: &executions, started: started, canceled: canceled}); err != nil {
		t.Fatal(err)
	}
	worker := testWorker(t, consumer, publisher)
	worker.Service.Executors = registry
	worker.FreezeLookup = func(context.Context) (bool, error) { return frozen.Load(), nil }
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	consumer.messages <- message
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}
	frozen.Store(true)
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("freeze did not interrupt execution")
	}
	select {
	case result := <-publisher.results:
		t.Fatalf("frozen job published terminal result: %+v", result)
	case ack := <-consumer.acked:
		t.Fatalf("frozen job was acknowledged: %s", ack)
	case <-time.After(100 * time.Millisecond):
	}
	// Simulate lease recovery returning the interrupted entry after resume.
	frozen.Store(false)
	consumer.messages <- message
	select {
	case <-consumer.acked:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not process reclaimed job after resume")
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not stop")
	}
}

type freezeTestConsumer struct {
	messages chan stream.Message
	acked    chan string
	received chan struct{}
}

func (c *freezeTestConsumer) Receive(ctx context.Context) (stream.Message, error) {
	select {
	case <-ctx.Done():
		return stream.Message{}, ctx.Err()
	case message := <-c.messages:
		c.received <- struct{}{}
		return message, nil
	}
}
func (c *freezeTestConsumer) Ack(_ context.Context, message stream.Message) error {
	c.acked <- message.ID
	return nil
}

type freezeTestPublisher struct{ results chan judge.JobResult }

func (p *freezeTestPublisher) PublishResult(_ context.Context, messageType string, payload any) error {
	if messageType != judge.MessageTypeJobResult {
		return errors.New("wrong message type")
	}
	p.results <- payload.(judge.JobResult)
	return nil
}

type freezeProbeExecutor struct {
	executions        *atomic.Int32
	started, canceled chan struct{}
}

func (freezeProbeExecutor) Kind() string { return judge.ProblemOutputOnly }
func (e freezeProbeExecutor) Execute(ctx context.Context, request executor.Request) judge.JobResult {
	if e.executions.Add(1) == 1 {
		e.started <- struct{}{}
		<-ctx.Done()
		e.canceled <- struct{}{}
	} else {
		e.started <- struct{}{}
	}
	return (fakeExecutor{}).Execute(ctx, request)
}

type waitForCancellationExecutor struct{ started chan struct{} }

func (e waitForCancellationExecutor) Kind() string { return judge.ProblemOutputOnly }

func (e waitForCancellationExecutor) Execute(ctx context.Context, request executor.Request) judge.JobResult {
	close(e.started)
	<-ctx.Done()
	return judge.JobResult{JobID: request.Job.JobID, RunID: request.Job.RunID, Attempt: request.Job.Attempt,
		Verdict: judge.VerdictSystemError, CaseResults: []judge.CaseResult{}, StartedAt: time.Now(), FinishedAt: time.Now()}
}

func TestMalformedMessageUsesDeadLetterBeforeAck(t *testing.T) {
	consumer := &fakeConsumer{messages: []stream.Message{{ID: "bad", Body: []byte(`{}`)}}}
	publisher := &fakePublisher{}
	deadLetter := &fakeDeadLetter{}
	worker := testWorker(t, consumer, publisher)
	worker.DeadLetter = deadLetter
	message := consumer.messages[0]
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(deadLetter.messages) != 1 || len(consumer.acked) != 1 || len(publisher.results) != 0 {
		t.Fatalf("dead=%v acked=%v results=%d", deadLetter.messages, consumer.acked, len(publisher.results))
	}
}

func TestMalformedMessageIsNotAckedWithoutDeadLetter(t *testing.T) {
	consumer := &fakeConsumer{messages: []stream.Message{{ID: "bad", Body: []byte(`{}`)}}}
	worker := testWorker(t, consumer, &fakePublisher{})
	if err := worker.Process(context.Background(), consumer.messages[0]); err == nil {
		t.Fatal("malformed message was accepted without dead-letter publisher")
	}
	if len(consumer.acked) != 0 {
		t.Fatal("malformed message was acknowledged")
	}
}

func TestSemanticValidationProducesSystemError(t *testing.T) {
	job := outputOnlyJob()
	job.Tests[0].Input = job.Tests[0].Submission
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	publisher := &fakePublisher{}
	worker := testWorker(t, consumer, publisher)
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(publisher.results) != 1 || len(consumer.acked) != 1 {
		t.Fatalf("results=%d acked=%v", len(publisher.results), consumer.acked)
	}
	if publisher.results[0].Verdict != judge.VerdictSystemError {
		t.Fatalf("result=%+v", publisher.results[0])
	}
}

func TestInvalidIdentityUsesDeadLetter(t *testing.T) {
	job := outputOnlyJob()
	job.JobID = "../escape"
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	deadLetter := &fakeDeadLetter{}
	worker := testWorker(t, consumer, &fakePublisher{})
	worker.DeadLetter = deadLetter
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(deadLetter.messages) != 1 || len(consumer.acked) != 1 {
		t.Fatalf("dead=%d acked=%v", len(deadLetter.messages), consumer.acked)
	}
}

func TestDuplicateCaseIdentityUsesDeadLetter(t *testing.T) {
	job := outputOnlyJob()
	job.Tests = append(job.Tests, judge.TestCase{CaseID: "case", Answer: job.Files[1].ID})
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	deadLetter := &fakeDeadLetter{}
	worker := testWorker(t, consumer, &fakePublisher{})
	worker.DeadLetter = deadLetter
	if err := worker.Process(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if len(deadLetter.messages) != 1 || len(consumer.acked) != 1 {
		t.Fatalf("dead=%d acked=%v", len(deadLetter.messages), consumer.acked)
	}
}

func TestProcessUsesIdempotencyIdentity(t *testing.T) {
	job := outputOnlyJob()
	message := jobMessage(t, job)
	consumer := &fakeConsumer{}
	publisher := &fakeOncePublisher{}
	worker := testWorker(t, consumer, publisher)
	for i := 0; i < 2; i++ {
		if err := worker.Process(context.Background(), message); err != nil {
			t.Fatal(err)
		}
	}
	if len(publisher.identities) != 2 || publisher.published != 1 {
		t.Fatalf("identities=%v published=%d", publisher.identities, publisher.published)
	}
}

func testWorker(t *testing.T, consumer stream.Consumer, publisher stream.ResultPublisher) Worker {
	registry := executor.NewRegistry()
	_ = registry.Register(fakeExecutor{})
	return Worker{
		Consumer: consumer, Publisher: publisher,
		Service: JudgeService{
			Executors: registry, Objects: object.NewRegistry(), WorkRoot: t.TempDir(),
		},
		PublishRetries: 1,
	}
}

type fakeExecutor struct{}

func (fakeExecutor) Kind() string { return judge.ProblemOutputOnly }

func (fakeExecutor) Execute(_ context.Context, request executor.Request) judge.JobResult {
	start := time.Now()
	cases := make([]judge.CaseResult, len(request.Job.Tests))
	for i, test := range request.Job.Tests {
		cases[i] = judge.CaseResult{
			JobID: request.Job.JobID, RunID: request.Job.RunID, CaseID: test.CaseID,
			CaseNo: i + 1, Verdict: judge.VerdictAccepted, Score: 100,
		}
	}
	return judge.JobResult{
		JobID: request.Job.JobID, RunID: request.Job.RunID, Attempt: request.Job.Attempt,
		Verdict: judge.VerdictAccepted, Score: 100, CaseCount: len(cases), CaseResults: cases,
		StartedAt: start, FinishedAt: time.Now(),
	}
}

type fakeConsumer struct {
	messages []stream.Message
	acked    []string
}

func (c *fakeConsumer) Receive(context.Context) (stream.Message, error) {
	if len(c.messages) == 0 {
		return stream.Message{}, context.DeadlineExceeded
	}
	message := c.messages[0]
	c.messages = c.messages[1:]
	return message, nil
}

func (c *fakeConsumer) Ack(_ context.Context, message stream.Message) error {
	c.acked = append(c.acked, message.ID)
	return nil
}

type fakePublisher struct{ results []judge.JobResult }

func (p *fakePublisher) PublishResult(_ context.Context, messageType string, payload any) error {
	if messageType != judge.MessageTypeJobResult {
		return errors.New("wrong message type")
	}
	result, ok := payload.(judge.JobResult)
	if !ok {
		return errors.New("wrong payload")
	}
	p.results = append(p.results, result)
	return nil
}

type fakeOncePublisher struct {
	identities []string
	published  int
}

func (p *fakeOncePublisher) PublishResult(context.Context, string, any) error {
	return errors.New("once publisher must be used")
}

func (p *fakeOncePublisher) PublishResultOnce(_ context.Context, identity string, _ judge.JobResult) (string, error) {
	p.identities = append(p.identities, identity)
	for _, existing := range p.identities[:len(p.identities)-1] {
		if existing == identity {
			return "existing", nil
		}
	}
	p.published++
	return "new", nil
}

type fakeDeadLetter struct{ messages []stream.Message }

func (p *fakeDeadLetter) PublishDeadLetter(_ context.Context, _ string, message stream.Message) error {
	p.messages = append(p.messages, message)
	return nil
}

func outputOnlyJob() judge.Job {
	source := judge.FileEntry{ID: "11111111-0000-4000-8000-000000000001", Kind: judge.FileSource,
		ObjectKey: "11111111-0000-4000-8000-000000000001", SHA256: zeroSHA, Bytes: 6}
	answer := judge.FileEntry{ID: "22222222-0000-4000-8000-000000000002", Kind: judge.FileAnswer,
		ObjectKey: "22222222-0000-4000-8000-000000000002", SHA256: zeroSHA, Bytes: 6}
	return judge.Job{
		JobID: "job", RunID: "run", Attempt: 1, SubmissionID: "submission",
		ProblemID: "problem", ProblemType: judge.ProblemOutputOnly,
		Storage: judge.StorageSpec{Kind: judge.StorageMinio, Endpoint: "objects.test:9000", Bucket: "hs-oj"},
		Files:   []judge.FileEntry{source, answer},
		Sources: []judge.SourceSpec{},
		Tests:   []judge.TestCase{{CaseID: "case", Answer: answer.ID, Submission: source.ID}},
	}
}

const zeroSHA = "0000000000000000000000000000000000000000000000000000000000000000"

func jobMessage(t *testing.T, job judge.Job) stream.Message {
	t.Helper()
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(stream.ResultEnvelope{SchemaVersion: 3, MessageType: judge.MessageTypeJob, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	return stream.Message{ID: "1", Body: body}
}

type rejectingResultPublisher struct{}

func (rejectingResultPublisher) PublishResult(context.Context, string, any) error {
	return errors.New("temporary fixture failure")
}

func TestMalformedIdentifiedJobIsNotAcknowledgedBeforeItsTerminalResult(t *testing.T) {
	job := outputOnlyJob()
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	message := stream.Message{ID: "malformed-known-identity", Body: []byte(`{"schema_version":999,"message_type":"judge.job","payload":` + string(payload) + `}`)}
	consumer := &fakeConsumer{}
	dead := &fakeDeadLetter{}
	worker := testWorker(t, consumer, rejectingResultPublisher{})
	worker.DeadLetter = dead
	worker.PublishRetries = 1
	if err := worker.Process(context.Background(), message); err == nil {
		t.Fatal("failed terminal publication was ignored")
	}
	if len(consumer.acked) != 0 || len(dead.messages) != 1 {
		t.Fatal("input was acknowledged without a durable terminal result")
	}
}

// Executor receives the original cancellation context, without a whole-job timer.
func TestJudgeDoesNotAddAWholeJobDeadline(t *testing.T) {
	for _, parentDeadline := range []bool{false, true} {
		ctx := context.Background()
		cancel := func() {}
		if parentDeadline {
			ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		}
		registry := executor.NewRegistry()
		probe := deadlineProbeExecutor{t: t, parent: ctx}
		if err := registry.Register(probe); err != nil {
			t.Fatal(err)
		}
		result := (JudgeService{Executors: registry, WorkRoot: t.TempDir()}).Judge(ctx, outputOnlyJob())
		cancel()
		if result.Verdict != judge.VerdictAccepted {
			t.Fatal(result.Verdict)
		}
	}
}

type deadlineProbeExecutor struct {
	t      *testing.T
	parent context.Context
}

func (deadlineProbeExecutor) Kind() string { return judge.ProblemOutputOnly }
func (p deadlineProbeExecutor) Execute(ctx context.Context, request executor.Request) judge.JobResult {
	deadline, has := ctx.Deadline()
	expected, expectedHas := p.parent.Deadline()
	if has != expectedHas || !deadline.Equal(expected) {
		p.t.Error("runtime added or changed the parent deadline")
	}
	return (fakeExecutor{}).Execute(ctx, request)
}
