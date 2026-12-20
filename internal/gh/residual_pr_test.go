package gh

import "testing"

func TestResidualPRRenderedIssueLinks(t *testing.T) {
	pr := ResidualPR{Repository: "o/r", Section: "Residual review findings filed for pre-release triage:\n- #44: First defect\n- #45: Second defect"}
	first := `<a href="https://github.com/o/r/issues/44"><strong>#44</strong></a>`
	second := `<a href="/o/r/issues/45">#45</a>`
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"both visible", first + second, true},
		{"HTML void and entity", first + `<br><a href="/o/r/issues/45">&hellip; #45</a>`, true},
		{"omitted", first, false},
		{"comment", first + "<!--" + second + "-->", false},
		{"code", first + `<pre>&lt;a href="/o/r/issues/45"&gt;#45&lt;/a&gt;</pre>`, false},
		{"plain text", first + "<p>#45</p>", false},
		{"foreign repository", first + `<a href="https://github.com/fork/r/issues/45">#45</a>`, false},
		{"foreign host", first + `<a href="https://example.invalid/o/r/issues/45">#45</a>`, false},
		{"hidden", first + "<div hidden>" + second + "</div>", false},
		{"empty anchor", first + `<a href="/o/r/issues/45"> </a>`, false},
		{"zero-width anchor", first + `<a href="/o/r/issues/45">&#x200B;</a>`, false},
		{"invisible Unicode anchor", first + `<a href="/o/r/issues/45"> &nbsp;&#x200D;&#xFE0F;&#x3164;&#x2800;</a>`, false},
		{"visible Unicode anchor", first + `<a href="/o/r/issues/45">&#x200B;修正</a>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pr.hasRenderedIssueLinks(tc.body); got != tc.want {
				t.Fatalf("hasRenderedIssueLinks = %t, want %t", got, tc.want)
			}
		})
	}
}
