// Copyright 2025 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package locking_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/runatlantis/atlantis/server/core/locking"
	"github.com/runatlantis/atlantis/server/events/models"
	"github.com/runatlantis/atlantis/server/events/vcs/common"
	"github.com/runatlantis/atlantis/server/logging"
	. "github.com/runatlantis/atlantis/testing"
)

// fakeLocker is an in-memory Locker. A project is locked by one pull request.
type fakeLocker struct {
	locks   map[string]models.ProjectLock
	listErr error
}

func newFakeLocker() *fakeLocker {
	return &fakeLocker{locks: map[string]models.ProjectLock{}}
}

func (f *fakeLocker) TryLock(p models.Project, workspace string, pull models.PullRequest, user models.User) (locking.TryLockResponse, error) {
	key := models.GenerateLockKey(p, workspace)
	if cur, ok := f.locks[key]; ok && cur.Pull.Num != pull.Num {
		return locking.TryLockResponse{LockAcquired: false, CurrLock: cur, LockKey: key}, nil
	}
	lock := models.ProjectLock{Project: p, Workspace: workspace, Pull: pull, User: user}
	f.locks[key] = lock
	return locking.TryLockResponse{LockAcquired: true, CurrLock: lock, LockKey: key}, nil
}

func (f *fakeLocker) Unlock(key string) (*models.ProjectLock, error) {
	lock, ok := f.locks[key]
	if !ok {
		return nil, nil
	}
	delete(f.locks, key)
	return &lock, nil
}

func (f *fakeLocker) UnlockIfOwnedByPull(project models.Project, workspace string, pullNum int) (*models.ProjectLock, error) {
	key := models.GenerateLockKey(project, workspace)
	lock, ok := f.locks[key]
	if !ok || lock.Pull.Num != pullNum {
		return nil, nil
	}
	delete(f.locks, key)
	return &lock, nil
}

func (f *fakeLocker) List() (map[string]models.ProjectLock, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := map[string]models.ProjectLock{}
	for k, v := range f.locks {
		out[k] = v
	}
	return out, nil
}

func (f *fakeLocker) UnlockByPull(repoFullName string, pullNum int) ([]models.ProjectLock, error) {
	var out []models.ProjectLock
	for k, v := range f.locks {
		if v.Pull.BaseRepo.FullName == repoFullName && v.Pull.Num == pullNum {
			out = append(out, v)
			delete(f.locks, k)
		}
	}
	return out, nil
}

func (f *fakeLocker) GetLock(key string) (*models.ProjectLock, error) {
	lock, ok := f.locks[key]
	if !ok {
		return nil, nil
	}
	return &lock, nil
}

// fakeLabeler records the label calls.
type fakeLabeler struct {
	calls  []string
	addErr error
	rmErr  error
}

func (f *fakeLabeler) AddPullLabel(_ logging.SimpleLogging, repo models.Repo, pull models.PullRequest, label string) error {
	f.calls = append(f.calls, fmt.Sprintf("add %s#%d %s", repo.FullName, pull.Num, label))
	return f.addErr
}

func (f *fakeLabeler) RemovePullLabel(_ logging.SimpleLogging, repo models.Repo, pull models.PullRequest, label string) error {
	f.calls = append(f.calls, fmt.Sprintf("remove %s#%d %s", repo.FullName, pull.Num, label))
	return f.rmErr
}

const testLabel = "atlantis locked"

var testRepo = models.Repo{FullName: "owner/repo"}

func pullNum(n int) models.PullRequest {
	return models.PullRequest{Num: n, BaseRepo: testRepo}
}

func setup(t *testing.T) (*locking.LabelingLocker, *fakeLocker, *fakeLabeler) {
	inner := newFakeLocker()
	labeler := &fakeLabeler{}
	return locking.NewLabelingLocker(inner, labeler, testLabel, logging.NewNoopLogger(t)), inner, labeler
}

func TestLabelingLocker_TryLockAddsLabelOnce(t *testing.T) {
	l, _, labeler := setup(t)
	p1 := models.NewProject("owner/repo", "a", "")
	p2 := models.NewProject("owner/repo", "b", "")

	resp, err := l.TryLock(p1, "default", pullNum(1), models.User{})
	Ok(t, err)
	Assert(t, resp.LockAcquired, "expected lock acquired")
	_, err = l.TryLock(p2, "default", pullNum(1), models.User{})
	Ok(t, err)
	// Plan again on a project that this pull request already holds.
	_, err = l.TryLock(p1, "default", pullNum(1), models.User{})
	Ok(t, err)

	Equals(t, []string{"add owner/repo#1 " + testLabel}, labeler.calls)
}

func TestLabelingLocker_TryLockNotAcquiredDoesNotLabel(t *testing.T) {
	l, _, labeler := setup(t)
	p := models.NewProject("owner/repo", "a", "")

	_, err := l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.calls = nil
	resp, err := l.TryLock(p, "default", pullNum(2), models.User{})
	Ok(t, err)
	Assert(t, !resp.LockAcquired, "expected lock not acquired")

	Equals(t, 0, len(labeler.calls))
}

func TestLabelingLocker_AddErrorIsRetriedAndNeverFailsTryLock(t *testing.T) {
	l, _, labeler := setup(t)
	labeler.addErr = errors.New("boom")
	p := models.NewProject("owner/repo", "a", "")

	resp, err := l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)
	Assert(t, resp.LockAcquired, "expected lock acquired")

	labeler.addErr = nil
	_, err = l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)

	Equals(t, []string{
		"add owner/repo#1 " + testLabel,
		"add owner/repo#1 " + testLabel,
	}, labeler.calls)
}

func TestLabelingLocker_UnsupportedProviderIsNotAnError(t *testing.T) {
	l, _, labeler := setup(t)
	labeler.addErr = common.ErrPullLabelsNotSupported
	_, err := l.TryLock(models.NewProject("owner/repo", "a", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
}

func TestLabelingLocker_UnlockKeepsLabelWhileOtherLocksRemain(t *testing.T) {
	l, _, labeler := setup(t)
	p1 := models.NewProject("owner/repo", "a", "")
	p2 := models.NewProject("owner/repo", "b", "")
	r1, err := l.TryLock(p1, "default", pullNum(1), models.User{})
	Ok(t, err)
	r2, err := l.TryLock(p2, "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.calls = nil

	_, err = l.Unlock(r1.LockKey)
	Ok(t, err)
	Equals(t, 0, len(labeler.calls))

	_, err = l.Unlock(r2.LockKey)
	Ok(t, err)
	Equals(t, []string{"remove owner/repo#1 " + testLabel}, labeler.calls)
}

func TestLabelingLocker_UnlockKeepsLabelForOtherPullOnly(t *testing.T) {
	l, _, labeler := setup(t)
	r1, err := l.TryLock(models.NewProject("owner/repo", "a", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
	_, err = l.TryLock(models.NewProject("owner/repo", "b", ""), "default", pullNum(2), models.User{})
	Ok(t, err)
	labeler.calls = nil

	_, err = l.Unlock(r1.LockKey)
	Ok(t, err)

	// Only pull request 1 loses its label.
	Equals(t, []string{"remove owner/repo#1 " + testLabel}, labeler.calls)
}

func TestLabelingLocker_UnlockOfMissingLockDoesNothing(t *testing.T) {
	l, _, labeler := setup(t)
	lock, err := l.Unlock("owner/repo/a/default/")
	Ok(t, err)
	Assert(t, lock == nil, "expected nil lock")
	Equals(t, 0, len(labeler.calls))
}

func TestLabelingLocker_UnlockIfOwnedByPull(t *testing.T) {
	l, _, labeler := setup(t)
	p := models.NewProject("owner/repo", "a", "")
	_, err := l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.calls = nil

	// Another pull request does not own the lock.
	_, err = l.UnlockIfOwnedByPull(p, "default", 2)
	Ok(t, err)
	Equals(t, 0, len(labeler.calls))

	_, err = l.UnlockIfOwnedByPull(p, "default", 1)
	Ok(t, err)
	Equals(t, []string{"remove owner/repo#1 " + testLabel}, labeler.calls)
}

func TestLabelingLocker_UnlockByPull(t *testing.T) {
	l, _, labeler := setup(t)
	_, err := l.TryLock(models.NewProject("owner/repo", "a", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
	_, err = l.TryLock(models.NewProject("owner/repo", "b", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.calls = nil

	locks, err := l.UnlockByPull("owner/repo", 1)
	Ok(t, err)
	Equals(t, 2, len(locks))
	Equals(t, []string{"remove owner/repo#1 " + testLabel}, labeler.calls)

	// A pull request without locks causes no VCS call.
	labeler.calls = nil
	_, err = l.UnlockByPull("owner/repo", 9)
	Ok(t, err)
	Equals(t, 0, len(labeler.calls))
}

func TestLabelingLocker_LabelIsAddedAgainAfterRemoval(t *testing.T) {
	l, _, labeler := setup(t)
	p := models.NewProject("owner/repo", "a", "")
	r, err := l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)
	_, err = l.Unlock(r.LockKey)
	Ok(t, err)
	_, err = l.TryLock(p, "default", pullNum(1), models.User{})
	Ok(t, err)

	Equals(t, []string{
		"add owner/repo#1 " + testLabel,
		"remove owner/repo#1 " + testLabel,
		"add owner/repo#1 " + testLabel,
	}, labeler.calls)
}

func TestLabelingLocker_ListErrorKeepsLabel(t *testing.T) {
	l, inner, labeler := setup(t)
	r, err := l.TryLock(models.NewProject("owner/repo", "a", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.calls = nil
	inner.listErr = errors.New("db down")

	_, err = l.Unlock(r.LockKey)
	Ok(t, err)
	Equals(t, 0, len(labeler.calls))
}

func TestLabelingLocker_RemoveErrorNeverFailsUnlock(t *testing.T) {
	l, _, labeler := setup(t)
	r, err := l.TryLock(models.NewProject("owner/repo", "a", ""), "default", pullNum(1), models.User{})
	Ok(t, err)
	labeler.rmErr = errors.New("boom")

	lock, err := l.Unlock(r.LockKey)
	Ok(t, err)
	Assert(t, lock != nil, "expected the released lock")
}
