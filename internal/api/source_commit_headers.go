package api

import (
	"context"
	"net/http"
	"net/url"
)

const (
	headerSourceCommitSHA     = "X-Revyl-Source-Commit-SHA"
	headerSourceCommitSubject = "X-Revyl-Source-Commit-Subject"

	sourceCommitSubjectMaxRunes = 200
)

// SourceCommit is the Git commit a source archive was packaged from, as the
// CLI read it at HEAD. It is sent for display beside the build and may not
// describe uncommitted files the archive also holds.
type SourceCommit struct {
	SHA     string
	Subject string
}

type sourceCommitContextKey struct{}

// WithSourceCommit returns a context whose requests carry commit as
// X-Revyl-Source-Commit-* headers. Endpoints other than the remote build
// trigger ignore them.
func WithSourceCommit(ctx context.Context, commit SourceCommit) context.Context {
	if commit.SHA == "" {
		return ctx
	}
	return context.WithValue(ctx, sourceCommitContextKey{}, commit)
}

func setSourceCommitHeaders(req *http.Request) {
	commit, ok := req.Context().Value(sourceCommitContextKey{}).(SourceCommit)
	if !ok {
		return
	}
	setIf(req, headerSourceCommitSHA, commit.SHA)
	subject := []rune(commit.Subject)
	if len(subject) > sourceCommitSubjectMaxRunes {
		subject = subject[:sourceCommitSubjectMaxRunes]
	}
	setIf(req, headerSourceCommitSubject, url.PathEscape(string(subject)))
}
