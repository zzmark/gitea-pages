package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	gitAskPassTokenEnv = "GITEA_PAGES_GIT_TOKEN"
	gitAskPassPath     = "/usr/local/lib/gitea-pages/git-askpass"
)

// maxGitErrorOutput bounds git output in errors; a full disk otherwise yields
// one line per file in the repository.
const maxGitErrorOutput = 2048

func gitError(operation string, err error, output []byte) error {
	text := strings.TrimSpace(SanitizeGitOutput(string(output)))
	if len(text) > maxGitErrorOutput {
		half := maxGitErrorOutput / 2
		text = strings.ToValidUTF8(text[:half], "") + "\n... output truncated ...\n" + strings.ToValidUTF8(text[len(text)-half:], "")
	}
	return fmt.Errorf("%s failed: %w, output: %s", operation, err, text)
}

func gitEnvironment() []string {
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=/tmp/gitea-pages-home",
		"LANG=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_LFS_SKIP_SMUDGE=1",
	}
}

// runGitClone runs a shallow HTTPS clone under the supplied deadline. Tokens
// are provided only through the child process environment to the image askpass
// helper, never in argv or URLs. Files are not checked out: runGitCheckout does
// that only after the size of the commit is known.
func runGitClone(ctx context.Context, gitBinary string, cloneURL *url.URL, targetDir, token string) error {
	if cloneURL == nil || cloneURL.Scheme != "https" || cloneURL.Host == "" || cloneURL.User != nil || cloneURL.RawQuery != "" || cloneURL.Fragment != "" {
		return fmt.Errorf("invalid HTTPS clone URL")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, gitBinary,
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "protocol.git.allow=never",
		"-c", "http.followRedirects=false",
		"clone", "--no-checkout", "--branch", "gh-pages", "--single-branch", "--depth", "1", "--", cloneURL.String(), targetDir,
	)
	cmd.Env = gitEnvironment()
	if token != "" {
		cmd.Env = append(cmd.Env, "GIT_ASKPASS="+gitAskPassPath, gitAskPassTokenEnv+"="+token)
	}

	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return gitError("git clone", err, output)
	}
	return nil
}

// runGitCheckout writes the cloned commit to disk after confirming that its
// files fit the site limit, so compressed content cannot exhaust the volume.
func runGitCheckout(ctx context.Context, gitBinary, checkoutDir string, maxBytes int64) error {
	list := exec.CommandContext(ctx, gitBinary, "-C", checkoutDir, "ls-tree", "-r", "-l", "-z", "HEAD")
	list.Env = gitEnvironment()
	var stderr bytes.Buffer
	list.Stderr = &stderr
	tree, err := list.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return gitError("git ls-tree", err, stderr.Bytes())
	}
	var total int64
	for _, entry := range strings.Split(string(tree), "\x00") {
		// <mode> SP <type> SP <object> SP+ <size> TAB <path>
		metadata, _, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(metadata)
		if len(fields) != 4 || fields[1] != "blob" {
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			return fmt.Errorf("read Git tree entry size: %w", err)
		}
		if size > maxBytes-total {
			return fmt.Errorf("%w: more than %d bytes", ErrSiteTooLarge, maxBytes)
		}
		total += size
	}

	checkout := exec.CommandContext(ctx, gitBinary, "-C", checkoutDir, "checkout", "--quiet", "--force", "HEAD")
	checkout.Env = gitEnvironment()
	output, err := checkout.CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return gitError("git checkout", err, output)
	}
	return nil
}

// cloneWorkDir holds temporary clones on the persistent data volume. The
// container's /tmp is a small tmpfs shared by all concurrent deployments.
func cloneWorkDir(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "clone-work")
}

// removeStaleClones clears clones left by a process that was killed. It must
// run before any deployment starts.
func removeStaleClones(dataDir string) error {
	workDir := cloneWorkDir(dataDir)
	if workDir == "" {
		return nil
	}
	return os.RemoveAll(workDir)
}

// GitOperations handles git clone and deployment operations
type GitOperations struct {
	pagesDir      string
	maxSiteSizeMB int64
	cloneTimeout  time.Duration
	gitBinary     string
	metadataKey   []byte
	workDir       string // Empty uses the system temporary directory.
}

// NewGitOperations creates a new GitOperations instance
func NewGitOperations(config *Config) *GitOperations {
	return &GitOperations{
		pagesDir:      config.PagesDir,
		maxSiteSizeMB: config.MaxSiteSizeMB,
		cloneTimeout:  config.CloneTimeout,
		gitBinary:     "git",
		metadataKey:   append([]byte(nil), config.MetadataSigningKey...),
		workDir:       cloneWorkDir(config.DataDir),
	}
}

// Deploy clones a verified repository into its validated target.
func (g *GitOperations) Deploy(ctx context.Context, repo VerifiedRepository, target SiteTarget) error {
	if repo.CloneURL == nil {
		return fmt.Errorf("verified repository clone URL is required")
	}
	return g.deploy(ctx, repo, target)
}

func (g *GitOperations) deploy(ctx context.Context, repo VerifiedRepository, target SiteTarget) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.validateTarget(target); err != nil {
		return err
	}
	// Create temp directory for cloning
	if g.workDir != "" {
		if err := os.MkdirAll(g.workDir, 0700); err != nil {
			return fmt.Errorf("failed to create clone work dir: %w", err)
		}
	}
	tempDir, err := os.MkdirTemp(g.workDir, "gitea-pages-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tempDir) // Cleanup temp dir after deployment

	// Clone into an otherwise empty directory.
	checkoutDir := filepath.Join(tempDir, "repository")
	if err := runGitClone(ctx, g.gitCommand(), repo.CloneURL, checkoutDir, repo.AccessToken); err != nil {
		return fmt.Errorf("failed to clone: %w", err)
	}
	if err := runGitCheckout(ctx, g.gitCommand(), checkoutDir, g.maxSiteSizeMB*1024*1024); err != nil {
		return fmt.Errorf("failed to check out: %w", err)
	}

	// Staging is created beside the target so replacement remains on one
	// filesystem and never exposes a partially copied site.
	if err := g.validateTarget(target); err != nil {
		return err
	}
	if err := ensureSecurePublicationParent(target); err != nil {
		return fmt.Errorf("secure deployment parent: %w", err)
	}
	parentDir := filepath.Dir(target.Path())
	staging, err := os.MkdirTemp(parentDir, ".staging-")
	if err != nil {
		return fmt.Errorf("create deployment staging directory: %w", err)
	}
	defer os.RemoveAll(staging)
	if err := g.copyFiles(checkoutDir, staging); err != nil {
		return fmt.Errorf("failed to copy files: %w", err)
	}
	revision, err := checkoutRevision(ctx, g.gitCommand(), checkoutDir)
	if err != nil {
		return err
	}
	if err := writeDeploymentRecord(staging, DeploymentRecord{
		RepositoryID: repo.ID, Owner: repo.Owner, Repository: repo.Name,
		Revision: revision, UpdatedAt: time.Now().UTC(),
	}, g.metadataKey); err != nil {
		return fmt.Errorf("record deployment: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return replaceSiteAtomically(staging, target)
}

func (g *GitOperations) gitCommand() string {
	if g.gitBinary == "" {
		return "git"
	}
	return g.gitBinary
}

// copyFiles copies files from source to destination
func (g *GitOperations) copyFiles(src, dst string) error {
	maxBytes := g.maxSiteSizeMB * 1024 * 1024
	var copied int64
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		// filepath.Walk presents Lstat metadata. Refuse any object whose
		// contents could resolve outside the checkout or have special I/O
		// behavior before creating anything in the staging directory.
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			return fmt.Errorf("%w: privileged mode on %q", ErrUnsafeCheckoutContent, relPath)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q", ErrUnsafeCheckoutContent, relPath)
		}
		if relPath != "." && info.Name() == ".git" {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if relPath == deploymentMetadataFile {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Other dot-prefixed files and directories are ordinary site content.

		dstPath := filepath.Join(dst, relPath)
		if info.IsDir() {
			if err := os.MkdirAll(dstPath, 0755); err != nil {
				return err
			}
			return os.Chmod(dstPath, 0755)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular entry %q", ErrUnsafeCheckoutContent, relPath)
		}
		if info.Size() > maxBytes-copied {
			return fmt.Errorf("%w: more than %d bytes", ErrSiteTooLarge, maxBytes)
		}
		return copyFileBounded(path, dstPath, &copied, maxBytes)
	})
}

// copyFileBounded copies one regular file with its final deployment mode and
// accounts for bytes as they are written, rather than trusting metadata alone.
func copyFileBounded(src, dst string, copied *int64, maxBytes int64) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	_, err = io.Copy(&maxSiteWriter{writer: dstFile, copied: copied, maxBytes: maxBytes}, srcFile)
	if err != nil {
		return err
	}
	return os.Chmod(dst, 0644)
}

type maxSiteWriter struct {
	writer   io.Writer
	copied   *int64
	maxBytes int64
}

func (w *maxSiteWriter) Write(p []byte) (int, error) {
	remaining := w.maxBytes - *w.copied
	if remaining <= 0 {
		return 0, ErrSiteTooLarge
	}
	if int64(len(p)) > remaining {
		n, err := w.writer.Write(p[:int(remaining)])
		*w.copied += int64(n)
		if err != nil {
			return n, err
		}
		return n, ErrSiteTooLarge
	}
	n, err := w.writer.Write(p)
	*w.copied += int64(n)
	return n, err
}

// RemoveGitDir removes the .git directory
func RemoveGitDir(gitDir string) error {
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		return nil // .git dir doesn't exist, nothing to do
	}
	return os.RemoveAll(gitDir)
}

func (g *GitOperations) validateTarget(target SiteTarget) error {
	pagesRoot, err := filepath.Abs(g.pagesDir)
	if err != nil {
		return fmt.Errorf("resolve pages root: %w", err)
	}
	if target.root == "" || target.root != pagesRoot {
		return fmt.Errorf("site target: %w", ErrUnsafeSiteTarget)
	}
	return target.validateExistingPath()
}

// CalculateDirSize calculates the total size of a directory in bytes
func CalculateDirSize(dirPath string) (int64, error) {
	var totalSize int64

	err := filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// Skip symlinks (they should have been filtered out already)
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		if !info.IsDir() {
			totalSize += info.Size()
		}

		return nil
	})

	return totalSize, err
}

// RemoveSite removes one validated deployed site directory.
func (g *GitOperations) RemoveSite(target SiteTarget) error {
	if err := g.validateTarget(target); err != nil {
		return err
	}
	return removeSiteSecurely(target)
}
