package job

// ProblemHandler captures policy differences between problem types. Execution
// remains in runtime so handlers do not depend on a particular sandbox.
type ProblemHandler interface {
	Type() ProblemType
	ContinueAfterFailure() bool
}

type StandardHandler struct{}

func (StandardHandler) Type() ProblemType          { return Standard }
func (StandardHandler) ContinueAfterFailure() bool { return false }

type SpecialJudgeHandler struct{}

func (SpecialJudgeHandler) Type() ProblemType          { return SpecialJudge }
func (SpecialJudgeHandler) ContinueAfterFailure() bool { return true }

type OutputOnlyHandler struct{}

func (OutputOnlyHandler) Type() ProblemType          { return OutputOnly }
func (OutputOnlyHandler) ContinueAfterFailure() bool { return true }

type InteractiveHandler struct{}

func (InteractiveHandler) Type() ProblemType          { return Interactive }
func (InteractiveHandler) ContinueAfterFailure() bool { return false }

func HandlerFor(kind ProblemType) ProblemHandler {
	switch kind {
	case SpecialJudge:
		return SpecialJudgeHandler{}
	case OutputOnly:
		return OutputOnlyHandler{}
	case Interactive:
		return InteractiveHandler{}
	default:
		return StandardHandler{}
	}
}
