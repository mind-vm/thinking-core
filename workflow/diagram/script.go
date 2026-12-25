package diagram

// Script is a workflow as Draw needs it: what runs in which order, without
// anything of the language it is written in. The package reads JavaScript
// itself (Generate); a front end for another language builds a Script from its
// own syntax tree.
//
// The front end must have checked the script: a call it names as one of the
// vocabulary is the call that runs.
type Script struct {
	Body []Stmt
	// End is where a run that meets no return ends.
	End Pos
	// Opaque are the functions the script defines, except for the branches of
	// all and race. A call made inside one says nothing about where in the
	// workflow it happens, so Locate asks for the call of the function.
	Opaque []Span
	// Warnings are shown to the author with the diagram.
	Warnings []string
}

// Span is a stretch of the author's code. To is exclusive.
type Span struct{ From, To Pos }

func (s Span) src() Src {
	return Src{Line: s.From.Line, Col: s.From.Col, EndLine: s.To.Line, EndCol: s.To.Col}
}

// StmtKind says what a statement does to the order things run in.
type StmtKind int

// The kinds of statement.
const (
	StmtPlain    StmtKind = iota // runs and goes on
	StmtBlock                    // Body
	StmtIf                       // Test, Body, Else
	StmtSwitch                   // Test, Cases; no case runs into the next
	StmtLoop                     // Test, Loop, Body; Else runs when the loop ends without a break
	StmtTry                      // Body, Handlers, Else, Finally
	StmtReturn                   // Text, Top, Calls
	StmtThrow                    // Text, Calls
	StmtBreak                    // the innermost loop
	StmtContinue                 // the innermost loop
)

// Stmt is one statement.
type Stmt struct {
	Kind StmtKind
	Span Span
	// Head is the part of an if, switch, loop or try before its body.
	Head Span
	// Top is the call the statement is about (x = f()), nil if there is none
	// or more to it. Calls are all calls the statement itself makes, Top
	// among them, in the order of the code.
	Top   *Call
	Calls []Call
	// Sets is the variable that gets the result of Top.
	Sets string
	// Text is the value of a return or throw as written.
	Text string

	Test     Test
	Loop     string // "while" or "for-of"
	Cases    []Case
	Handlers []Handler
	Body     []Stmt
	Else     []Stmt
	Finally  []Stmt
}

// Test is what a branch or loop decides by.
type Test struct {
	Span Span
	// Label is the label of when(), or else the condition as written.
	Label string
	// Condition is what is compared, in words, if the front end can say it: a
	// label is written by the author and may claim something else.
	Condition string
	// Asks is the approval the condition consists of, with Not if the test is
	// for its refusal: when("declined", not approve(...)). It is among Calls.
	Asks *Call
	// When is where when() is called, as the runtime reports it; nil without.
	When *Pos
	// Calls are the calls of the condition, without when(). Once says that a
	// loop makes them only at its start.
	Calls []Call
	Once  bool
	// Always says that a loop ends only by break or return.
	Always bool
	// Var is set if the condition is only a variable, or with Not its negation.
	Var string
	Not bool
}

// Case is one way out of a switch.
type Case struct {
	Label   string
	Default bool
	Span    Span
	Calls   []Call
	Body    []Stmt
}

// Handler is what a try does with some or all errors.
type Handler struct {
	Label string // which errors, as written; empty for all
	Body  []Stmt
}

// Call kinds. A pack function that is no effect is CallPack; CallPlain is
// everything that does not leave the script.
const (
	CallPlain   = ""
	CallPack    = callPack
	CallEffect  = kindEffect
	CallAgent   = "agent"
	CallApprove = "approve"
	// CallReview draws like CallApprove. Its answer is an object, so an if is
	// folded into it when Test.Var is "<name>.approved".
	CallReview   = "review"
	CallAll      = "all"
	CallRace     = "race"
	CallSignal   = "signal"
	CallStage    = "stage"
	CallContinue = "continueAsNew"
)

// Call is one call.
type Call struct {
	Kind string
	// Name is the agent, role, signal or stage, or the name the engine knows
	// the function by. Written is how the script calls it.
	Name, Written string
	// At is the position the runtime reports for the call.
	At   Pos
	Span Span
	// Deadline is the ttl or timeout as written.
	Deadline string
	// Args are the arguments in words, each with the name of its parameter,
	// of a pack function or an effect.
	Args []string
	// Remind, Postpone and Then are what an approval says about a question
	// nobody answers: two durations as written, and the next roles in order.
	Remind, Postpone string
	Then             []string
	// Next is the input of continueAsNew as written.
	Next string
	// Branches are those of all and race.
	Branches []Branch
	// Silent is a call that does nothing a reader needs to know.
	Silent bool
}

// Branch is one function given to all or race.
type Branch struct {
	Span Span
	Call Call
	// Each says for what the branch is repeated, as written; empty for one.
	Each string
}
