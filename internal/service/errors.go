package service

import "errors"

var (
	ErrInvalidAuthState            = errors.New("invalid auth state")
	ErrFailedToCompleteGitHubLogin = errors.New("failed to complete GitHub login")
	ErrFailedToLoadGitHubProfile   = errors.New("failed to load GitHub profile")
	ErrFailedToCreateSession       = errors.New("could not create session")
	ErrInvalidGithubRepo           = errors.New("invalid github repo")
	ErrRepoRequired                = errors.New("github repo is required")
	ErrActiveRunLimit              = errors.New("you already have a run in progress; wait for it to finish")
)
