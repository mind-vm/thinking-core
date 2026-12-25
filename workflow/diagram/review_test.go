package diagram

import "testing"

// review() is an approval with the same two ways out; the if that asks for its
// yes is folded into it as approve()'s is, and any other question about the
// answer stays a branch of its own.
func TestReviewIsDrawnAsAnApproval(t *testing.T) {
	for name, tc := range map[string]struct {
		test string
		fold bool
	}{
		"yes":        {`r.approved`, true},
		"no":         {`!r.approved`, true},
		"the object": {`r`, false},
		"expired":    {`r.expired`, false},
	} {
		g := gen(t, `stage("s"); const r = review("sales", { body: "x" }, { edit: ["body"], ttl: ms("2d") });
if (when("frage", `+tc.test+`)) { return 1; }
return r.data;`)
		n := node(t, g, "s/approval:sales")
		if n.Type != kindApproval || n.Data["ttl"] != `ms("2d")` || n.Data["role"] != "sales" {
			t.Fatalf("%s: node = %+v", name, n)
		}
		if folded := n.Data["when"] == "frage"; folded != tc.fold {
			t.Errorf("%s: folded = %v, want %v", name, folded, tc.fold)
		}
	}
}

// What the person made of the data is used after the approval, so its value
// has a wire although approve()'s, a plain yes, has none.
func TestReviewAnswerFeedsTheStepsBehindIt(t *testing.T) {
	bp, err := BlueprintOf(`stage("s"); const r = review("sales", { body: "x" }, { edit: ["body"] });
if (when("frei", r.approved)) { crm.store(r.data); }
return 1;`, leadOpts(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBlueprint(t, bp); err != nil {
		t.Error(err)
	}
	for _, e := range bp.Edges {
		if e.Source == "s/approval:sales" && e.SourceHandle == "v:data" {
			return
		}
	}
	t.Errorf("no wire leaves the review: %+v", bp.Edges)
}

func TestDrawFoldsAReview(t *testing.T) {
	ask := does(1, CallReview, "sales")
	ask.Sets = "r"
	no := asks(2, "no")
	no.Var, no.Not = "r.approved", true
	g := draw(t, Script{End: Pos{9, 1}, Body: []Stmt{ask, {Kind: StmtIf, Span: at(2), Head: at(2), Test: no, Body: []Stmt{{Kind: StmtReturn, Span: at(3)}}}, does(4, CallPack, "book")}})
	wantLines(t, g, "/approval:sales#rejected->/end:1", "/approval:sales#approved->/code:book", "/code:book#out->/end:2")
}
