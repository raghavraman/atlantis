// Copyright 2025 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package locking

import (
	"errors"
	"fmt"
	"sync"

	"github.com/runatlantis/atlantis/server/events/models"
	"github.com/runatlantis/atlantis/server/events/vcs/common"
	"github.com/runatlantis/atlantis/server/logging"
)

// PullLabeler adds and removes labels on pull requests.
// The VCS client implements it.
type PullLabeler interface {
	AddPullLabel(logger logging.SimpleLogging, repo models.Repo, pull models.PullRequest, label string) error
	RemovePullLabel(logger logging.SimpleLogging, repo models.Repo, pull models.PullRequest, label string) error
}

// LabelingLocker wraps a Locker. It adds a label to each pull request that holds
// at least one project lock. It removes the label when the pull request no
// longer holds any lock.
//
// Labeling is best effort. A labeling error is logged and never fails a lock
// operation.
type LabelingLocker struct {
	Locker

	labeler PullLabeler
	label   string
	logger  logging.SimpleLogging

	// mu serializes label decisions and VCS calls so that a release cannot
	// remove a label that a concurrent acquire just decided to keep.
	mu sync.Mutex
	// labeled holds the pull requests that this process already labeled.
	// It saves one VCS call for each lock acquire after the first.
	labeled map[string]struct{}
}

// NewLabelingLocker returns a Locker that labels the pull requests that hold locks.
func NewLabelingLocker(inner Locker, labeler PullLabeler, label string, logger logging.SimpleLogging) *LabelingLocker {
	return &LabelingLocker{
		Locker:  inner,
		labeler: labeler,
		label:   label,
		logger:  logger,
		labeled: make(map[string]struct{}),
	}
}

// TryLock acquires the lock and labels the pull request that holds it.
func (l *LabelingLocker) TryLock(p models.Project, workspace string, pull models.PullRequest, user models.User) (TryLockResponse, error) {
	resp, err := l.Locker.TryLock(p, workspace, pull, user)
	if err != nil || !resp.LockAcquired {
		return resp, err
	}
	l.addLabel(pull)
	return resp, nil
}

// Unlock releases the lock. It removes the label when the pull request holds no more locks.
func (l *LabelingLocker) Unlock(key string) (*models.ProjectLock, error) {
	lock, err := l.Locker.Unlock(key)
	if err != nil || lock == nil {
		return lock, err
	}
	l.removeLabelIfNoLocks(lock.Pull)
	return lock, nil
}

// UnlockIfOwnedByPull releases the lock when the pull request owns it.
// It removes the label when the pull request holds no more locks.
func (l *LabelingLocker) UnlockIfOwnedByPull(project models.Project, workspace string, pullNum int) (*models.ProjectLock, error) {
	lock, err := l.Locker.UnlockIfOwnedByPull(project, workspace, pullNum)
	if err != nil || lock == nil {
		return lock, err
	}
	l.removeLabelIfNoLocks(lock.Pull)
	return lock, nil
}

// UnlockByPull releases all locks of the pull request and removes its label.
func (l *LabelingLocker) UnlockByPull(repoFullName string, pullNum int) ([]models.ProjectLock, error) {
	locks, err := l.Locker.UnlockByPull(repoFullName, pullNum)
	if err != nil || len(locks) == 0 {
		return locks, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removeLabel(locks[0].Pull)
	return locks, nil
}

func (l *LabelingLocker) addLabel(pull models.PullRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()

	key := pullKey(pull)
	if _, ok := l.labeled[key]; ok {
		return
	}
	if err := l.labeler.AddPullLabel(l.logger, pull.BaseRepo, pull, l.label); err != nil {
		l.logLabelError("adding", pull, err)
		return
	}
	l.labeled[key] = struct{}{}
}

func (l *LabelingLocker) removeLabelIfNoLocks(pull models.PullRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()

	locks, err := l.Locker.List()
	if err != nil {
		l.logger.Warn("listing locks to decide on the label of pull request %q: %s", pullKey(pull), err)
		return
	}
	for _, lock := range locks {
		if pullKey(lock.Pull) == pullKey(pull) {
			return
		}
	}
	l.removeLabel(pull)
}

// removeLabel must run with l.mu held.
func (l *LabelingLocker) removeLabel(pull models.PullRequest) {
	if err := l.labeler.RemovePullLabel(l.logger, pull.BaseRepo, pull, l.label); err != nil {
		l.logLabelError("removing", pull, err)
		return
	}
	delete(l.labeled, pullKey(pull))
}

func (l *LabelingLocker) logLabelError(action string, pull models.PullRequest, err error) {
	if errors.Is(err, common.ErrPullLabelsNotSupported) {
		l.logger.Debug("not %s label %q on pull request %q: %s", action, l.label, pullKey(pull), err)
		return
	}
	l.logger.Warn("%s label %q on pull request %q: %s", action, l.label, pullKey(pull), err)
}

func pullKey(pull models.PullRequest) string {
	return fmt.Sprintf("%s#%d", pull.BaseRepo.FullName, pull.Num)
}
