package github

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/murasame29/image-updater/internal/model"
)

func testSignature() object.Signature {
	return object.Signature{Name: "test", Email: "test@example.com", When: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)}
}

// commitFile writes name and commits it on the current branch of repo.
func commitFile(t *testing.T, repo *gogit.Repository, dir, name, content string) {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	worktree, err := repo.Worktree()
	require.NoError(t, err)
	_, err = worktree.Add(name)
	require.NoError(t, err)
	_, err = worktree.Commit(content, &gogit.CommitOptions{Author: pointerTo(testSignature())})
	require.NoError(t, err)
}

func pushRef(t *testing.T, repo *gogit.Repository, spec string) {
	t.Helper()
	require.NoError(t, repo.Push(&gogit.PushOptions{RefSpecs: []config.RefSpec{config.RefSpec(spec)}}))
}

// TestCheckoutPushDetectsAnExistingBranchFromAShallowClone reproduces a
// redelivered event: the update branch of an earlier attempt is still on the
// remote, main has moved since, and the working copy is a depth 1 clone that
// does not hold the history the fast forward check walks.
func TestCheckoutPushDetectsAnExistingBranchFromAShallowClone(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	_, err := gogit.PlainInit(remoteDir, true)
	require.NoError(t, err)

	seedDir := t.TempDir()
	seed, err := gogit.PlainInit(seedDir, false)
	require.NoError(t, err)
	_, err = seed.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteDir}})
	require.NoError(t, err)

	commitFile(t, seed, seedDir, "kustomization.yaml", "tag: v1")
	pushRef(t, seed, "refs/heads/master:refs/heads/main")

	worktree, err := seed.Worktree()
	require.NoError(t, err)
	require.NoError(t, worktree.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("update"), Create: true}))
	commitFile(t, seed, seedDir, "kustomization.yaml", "tag: v2 (earlier attempt)")
	pushRef(t, seed, "refs/heads/update:refs/heads/update")

	require.NoError(t, worktree.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("master")}))
	commitFile(t, seed, seedDir, "other.yaml", "main moved")
	pushRef(t, seed, "refs/heads/master:refs/heads/main")

	cloneDir := t.TempDir()
	clone, err := gogit.PlainClone(cloneDir, false, &gogit.CloneOptions{
		URL:           remoteDir,
		ReferenceName: plumbing.NewBranchReferenceName("main"),
		SingleBranch:  true,
		Depth:         1,
		Tags:          gogit.NoTags,
	})
	require.NoError(t, err)

	co := &checkout{dir: cloneDir, repo: clone, signature: testSignature}
	ctx := context.Background()
	require.NoError(t, co.CreateBranch(ctx, "update"))
	commitFile(t, clone, cloneDir, "kustomization.yaml", "tag: v2 (redelivery)")

	err = co.Push(ctx, "update")
	require.ErrorIs(t, err, model.ErrDuplicatePullRequest)
}

func TestCheckoutPushPublishesANewBranch(t *testing.T) {
	t.Parallel()

	remoteDir := t.TempDir()
	_, err := gogit.PlainInit(remoteDir, true)
	require.NoError(t, err)

	seedDir := t.TempDir()
	seed, err := gogit.PlainInit(seedDir, false)
	require.NoError(t, err)
	_, err = seed.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteDir}})
	require.NoError(t, err)
	commitFile(t, seed, seedDir, "kustomization.yaml", "tag: v1")
	pushRef(t, seed, "refs/heads/master:refs/heads/main")

	cloneDir := t.TempDir()
	clone, err := gogit.PlainClone(cloneDir, false, &gogit.CloneOptions{
		URL: remoteDir, ReferenceName: plumbing.NewBranchReferenceName("main"), SingleBranch: true, Depth: 1,
	})
	require.NoError(t, err)

	co := &checkout{dir: cloneDir, repo: clone, signature: testSignature}
	ctx := context.Background()
	require.NoError(t, co.CreateBranch(ctx, "update"))
	commitFile(t, clone, cloneDir, "kustomization.yaml", "tag: v2")

	require.NoError(t, co.Push(ctx, "update"))

	remote, err := gogit.PlainOpen(remoteDir)
	require.NoError(t, err)
	_, err = remote.Reference(plumbing.NewBranchReferenceName("update"), false)
	require.NoError(t, err)
}
