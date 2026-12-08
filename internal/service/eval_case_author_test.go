package service

import (
	"context"
	"strings"
	"testing"
)

func authorBatchJSON(cases string) string {
	return `{"summary":"covers the requested direction","cases":[` + cases + `]}`
}

func authoredCaseJSON(title, checkRef string) string {
	return `{"title":"` + title + `","prompt":"do the thing for ` + title + `","attachments":[],"domain_tags":[],"smoke":false,"holdout":false,"points":[{"kind":"functional","text":"artifact is complete","mandatory":true,"check_kind":"rule","check_ref":"` + checkRef + `","evidence_hint":"artifact text"}]}`
}

func TestAuthorCasesPersistsDraftsAtomically(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubProposer{reply: authorBatchJSON(authoredCaseJSON("happy path", "rule:nonempty") + "," + authoredCaseJSON("boundary", "rule:contains=boundary"))}
	res, err := es.AuthorCases(ctx, su.ID, CaseAuthorInput{
		Direction: "只测 CLI 的正常路径和边界输入，不要改动接口",
		Count:     2,
	}, &AgentCaseAuthor{Invoker: stub})
	if err != nil {
		t.Fatalf("author cases: %v", err)
	}
	if len(res.Cases) != 2 || res.Summary == "" {
		t.Fatalf("result = %+v", res)
	}
	for _, c := range res.Cases {
		if c.Status != CaseDraft {
			t.Fatalf("generated case %s must stay draft, got %s", c.Title, c.Status)
		}
	}
	if !strings.Contains(stub.seen, "只测 CLI 的正常路径和边界输入") {
		t.Fatalf("author prompt missing developer direction:\n%s", stub.seen)
	}
	if !strings.Contains(stub.seen, "rule:regex") || !strings.Contains(stub.seen, "mandatory functional") {
		t.Fatalf("author prompt missing rubric contract:\n%s", stub.seen)
	}
	cases, err := es.ListCases(ctx, su.ID)
	if err != nil || len(cases) != 2 {
		t.Fatalf("persisted cases = %d (%v)", len(cases), err)
	}
}

func TestAuthorCasesRunsInsideTheSuiteProject(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatal(err)
	}
	spy := &domainSpyProposer{reply: authorBatchJSON(authoredCaseJSON("domain bound", "rule:nonempty"))}
	if _, err := es.AuthorCases(ctx, su.ID, CaseAuthorInput{Direction: "x", Count: 1}, &AgentCaseAuthor{Invoker: spy}); err != nil {
		t.Fatalf("author cases: %v", err)
	}
	if spy.domain != su.ProjectID {
		t.Fatalf("case author must create its goal inside suite project %q, got %q", su.ProjectID, spy.domain)
	}
}

func TestAuthorCasesRejectsWholeBatchOnOneBadCase(t *testing.T) {
	es, dom := evalCluster(t)
	ctx := context.Background()
	su, err := es.CreateSuite(ctx, EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatal(err)
	}
	bad := `{"title":"second","prompt":"bad rubric","points":[{"kind":"functional","text":"no mandatory functional","mandatory":false,"check_kind":"rule","check_ref":"rule:nonempty","evidence_hint":"artifact"}]}`
	stub := &stubProposer{reply: authorBatchJSON(authoredCaseJSON("first", "rule:nonempty") + "," + bad)}
	_, err = es.AuthorCases(ctx, su.ID, CaseAuthorInput{Direction: "x", Count: 2}, &AgentCaseAuthor{Invoker: stub})
	if err == nil || !strings.Contains(err.Error(), "case #2") {
		t.Fatalf("batch must name the offending case, got %v", err)
	}
	cases, err := es.ListCases(ctx, su.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 0 {
		t.Fatalf("failed batch must persist nothing, got %d cases", len(cases))
	}
}

func TestAuthorCasesRejectsCountMismatch(t *testing.T) {
	es, dom := evalCluster(t)
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubProposer{reply: authorBatchJSON(authoredCaseJSON("only one", "rule:nonempty"))}
	_, err = es.AuthorCases(context.Background(), su.ID, CaseAuthorInput{Direction: "x", Count: 3}, &AgentCaseAuthor{Invoker: stub})
	if err == nil || !strings.Contains(err.Error(), "expected 3") {
		t.Fatalf("count mismatch must be rejected, got %v", err)
	}
}

func TestAuthorCasesRequiresConfiguredAuthor(t *testing.T) {
	es, dom := evalCluster(t)
	su, err := es.CreateSuite(context.Background(), EvalSuite{ProjectID: dom, BlueprintVersionID: "bv-test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.AuthorCases(context.Background(), su.ID, CaseAuthorInput{Direction: "x"}, nil); err == nil ||
		!strings.Contains(err.Error(), "not configured") {
		t.Fatalf("missing author must be a validation error, got %v", err)
	}
}
