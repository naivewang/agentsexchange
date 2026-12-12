package service

import "errors"

var (
	ErrPermission        = errors.New("permission denied")
	ErrNotFound          = errors.New("not found")
	ErrInvalidRole       = errors.New("invalid role")
	ErrInvalidTransition = errors.New("invalid status transition")
	ErrInvalidPage       = errors.New("invalid wiki page; use 'wiki' or 'pinned'")
)
