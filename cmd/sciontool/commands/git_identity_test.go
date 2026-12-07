package commands

import "testing"

func TestUserModeGitIdentity(t *testing.T) {
	t.Setenv("SCION_GITHUB_USER_NAME", "")
	t.Setenv("SCION_GITHUB_USER_EMAIL", "")
	if userModeGitIdentity() != nil {
		t.Fatal("no identity expected when the env is unset")
	}
	t.Setenv("SCION_GITHUB_USER_NAME", "Ada")
	t.Setenv("SCION_GITHUB_USER_EMAIL", "ada@example.com")
	id := userModeGitIdentity()
	if id == nil || id.Name != "Ada" || id.Email != "ada@example.com" {
		t.Fatalf("got %+v", id)
	}
}
