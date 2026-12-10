// Package credentialfixture provides inert credential shapes for boundary tests.
package credentialfixture

const (
	classicBody = "aB3dE5fG7hI9jK1mN3pQ5rS7tU9vW1xY3zA5"
	fineBody    = "mQvmaTor2lLXuf8VV7GjwR_JU8Bs9jVwTQpJTJ2cXsrrKHdfBPc56U4wJyOR5AnTgLsFO1g9PJ5QPtwhiM"

	GitHubPAT            = "ghp_" + classicBody
	GitHubFineGrainedPAT = "github_pat_" + fineBody
)

type Token struct {
	Name  string
	Value string
}

func GitHub() []Token {
	return []Token{
		{"fine-grained", GitHubFineGrainedPAT},
		{"classic", GitHubPAT},
		{"oauth", "gho_" + classicBody},
		{"app user", "ghu_" + classicBody},
		{"app installation", "ghs_" + classicBody},
		{"stateless installation", "ghs_" + "123456_eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJleGFtcGxlIn0.c2lnbmF0dXJlLXRlc3RfZGF0YQ"},
		{"refresh", "ghr_" + classicBody},
		{"partial opaque body", "gho_" + classicBody[:20]},
	}
}
