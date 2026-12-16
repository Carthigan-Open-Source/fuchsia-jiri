// Copyright 2018 The Fuchsia Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cipd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.fuchsia.dev/jiri"
	"go.fuchsia.dev/jiri/cmdline"
	"go.fuchsia.dev/jiri/log"
	"go.fuchsia.dev/jiri/osutil"
	"go.fuchsia.dev/jiri/retry"
	"go.fuchsia.dev/jiri/version"
)

const (
	cipdBackend            = "https://chrome-infra-packages.appspot.com"
	exitCodeNoValidToken   = 1
	cipdManifestInvalidErr = cmdline.ErrExitCode(25)
)

var (
	// CurrentPlatform represents the current runtime platform in cipd platform notation.
	CurrentPlatform Platform
	cipdOS          string
	cipdArch        string
	bootstrapMu     sync.Mutex
	selfUpdated     bool
	templateRE      = regexp.MustCompile(`\${[^}]*}`)

	// ErrSkipTemplate may be returned from Resolver.Resolve to indicate that
	// a given resolution doesn't apply to the current template parameters. For
	// example, resolving `"foo/${os=linux,mac}"` with a template parameter of
	// "os" == "win", would return ErrSkipTemplate.
	ErrSkipTemplate = errors.New("package template does not apply to the current system")

	//go:embed cipd_client_version
	untrimmedCipdVersion string
	//go:embed cipd_client_version.digests
	cipdVersionDigest string

	// cipdVersion is the pinned version of the CIPD CLI.
	//
	// Run `scripts/update_cipd.sh` to update the pin.
	//
	// Spaces must be trimmed because it's read from an embedded text file that
	// may contain trailing newlines.
	cipdVersion = strings.TrimSpace(untrimmedCipdVersion)

	// Matches legacy CIPD instance IDs
	hexMatcher = regexp.MustCompile("[a-fA-F0-9]{40}")

	// Matches allowed CIPD ref alphabet
	pkgRefMatcher = regexp.MustCompile(`^[a-z0-9_./\-]{1,256}$`)
)

func init() {
	cipdOS = runtime.GOOS
	cipdArch = runtime.GOARCH
	if cipdOS == "darwin" {
		cipdOS = "mac"
	}
	if cipdArch == "arm" {
		cipdArch = "armv6l"
	}
	CurrentPlatform = Platform{cipdOS, cipdArch}
}

// Version returns the pinned version of the CIPD CLI.
func Version() string {
	return cipdVersion
}

// FetchBinary downloads CIPD to the specified path.
func FetchBinary(ctx context.Context, binaryPath string) error {
	// Fetch cipd digest
	digest, _, err := fetchDigest(CurrentPlatform.String())
	if err != nil {
		return err
	}
	return fetchBinaryImpl(ctx, binaryPath, CurrentPlatform.String(), cipdVersion, digest)
}

func fetchBinaryImpl(ctx context.Context, binaryPath, platform, version, digest string) error {
	cipdURL := fmt.Sprintf("%s/client?platform=%s&version=%s", cipdBackend, platform, version)
	data, err := fetchFile(ctx, cipdURL)
	if err != nil {
		return err
	}
	if verified, err := verifyDigest(data, digest); err != nil || !verified {
		if err != nil {
			return err
		}
		return errors.New("cipd failed integrity test")
	}
	// cipd binary verified. Save to disk
	if _, err := os.Stat(filepath.Dir(binaryPath)); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(binaryPath), 0755); err != nil {
			return fmt.Errorf("failed to create parent directory %q for cipd: %v", filepath.Dir(binaryPath), err)
		}
	}
	return writeFile(binaryPath, data)
}

// Bootstrap returns the path of a valid cipd binary. It will fetch cipd from
// remote if a valid cipd binary is not found. It will update cipd if there
// is a new version.
func Bootstrap(ctx context.Context) error {
	bootstrapMu.Lock()
	defer bootstrapMu.Unlock()

	checkout := jiri.CheckoutFromContext(ctx)
	checkValidity := func() error {
		fileInfo, err := os.Stat(checkout.CIPDPath())
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("cipd binary was not found at %q", checkout.CIPDPath())
			}
			return err
		}
		// Check if cipd binary has execution permission
		if fileInfo.Mode()&0111 == 0 {
			return fmt.Errorf("cipd binary at %q is not executable", checkout.CIPDPath())
		}
		return nil
	}

	if err := checkValidity(); err != nil {
		// Could not find cipd binary or cipd is invalid
		// Bootstrap it from scratch
		return FetchBinary(ctx, checkout.CIPDPath())
	}
	// cipd is found, do self update (skip in tests to avoid flakiness and races)
	if flag.Lookup("test.v") == nil {
		return runSelfUpdateOncePerProcess(
			&selfUpdated,
			func() error { return selfUpdate(ctx, checkout.CIPDPath(), cipdVersion) },
			func() error { return FetchBinary(ctx, checkout.CIPDPath()) },
		)
	}
	return nil
}

func runSelfUpdateOncePerProcess(updated *bool, selfUpdateFn, fetchBinaryFn func() error) error {
	if *updated {
		return nil
	}
	if err := selfUpdateFn(); err != nil {
		// Self update is unsuccessful, redo bootstrap.
		if fetchErr := fetchBinaryFn(); fetchErr != nil {
			return fetchErr
		}
	}
	*updated = true
	return nil
}

// FuchsiaPlatform returns a Platform struct which can be used in
// determining the correct path for prebuilt packages. It replace
// the os and arch names from cipd format to a format used by
// Fuchsia developers.
func FuchsiaPlatform(plat Platform) Platform {
	retPlat := Platform{
		OS:   plat.OS,
		Arch: plat.Arch,
	}
	// Currently cipd use "amd64" for x86_64 while fuchsia use "x64",
	// replace "amd64" with "x64".
	// There might be other differences that need to be addressed in
	// the future.
	switch retPlat.Arch {
	case "amd64":
		retPlat.Arch = "x64"
	}
	return retPlat
}

func fetchDigest(platform string) (digest, method string, err error) {
	var digestBuf bytes.Buffer
	digestBuf.Write([]byte(cipdVersionDigest))
	digestScanner := bufio.NewScanner(&digestBuf)
	for digestScanner.Scan() {
		curLine := digestScanner.Text()
		if len(curLine) == 0 || curLine[0] == '#' {
			// Skip comment or empty line
			continue
		}
		fields := strings.Fields(curLine)
		if len(fields) != 3 {
			return "", "", errors.New("unsupported cipd digest file format")
		}
		if fields[0] == platform {
			digest = fields[2]
			method = fields[1]
			err = nil
			return
		}
	}
	return "", "", errors.New("no matching platform found in cipd digest file")
}

func selfUpdate(ctx context.Context, cipdPath, cipdVersion string) error {
	args := []string{"selfupdate", "-version", cipdVersion, "-service-url", cipdBackend}
	return runCommandWithRetry(ctx, func() *exec.Cmd {
		return osutil.CommandContext(ctx, cipdPath, args...)
	})
}

func writeFile(filePath string, data []byte) error {
	tempFile, err := os.CreateTemp(path.Dir(filePath), "cipd.*")
	if err != nil {
		return err
	}
	defer tempFile.Close()
	defer os.Remove(tempFile.Name())
	if _, err := tempFile.Write(data); err != nil {
		// Write errors
		return errors.New("I/O error while downloading cipd binary")
	}
	// Set mode to rwxr-xr-x
	if err := tempFile.Chmod(0o755); err != nil {
		// Chmod errors
		return errors.New("I/O error while adding executable permission to cipd binary")
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	return os.Rename(tempFile.Name(), filePath)
}

func verifyDigest(data []byte, cipdDigest string) (bool, error) {
	hash := sha256.Sum256(data)
	hashString := fmt.Sprintf("%x", hash)
	if hashString == strings.ToLower(cipdDigest) {
		return true, nil
	}
	return false, nil
}

func getUserAgent() string {
	ua := "jiri/" + version.GitCommit
	if version.GitCommit == "" {
		ua += "debug"
	}
	return ua
}

func fetchFile(ctx context.Context, url string) ([]byte, error) {
	// Retry the fetch a hardcoded number of times. checkout.Attempts is intended
	// to only apply to Git operations, and Git operation retries may be
	// disabled even when HTTP file fetches should still be retried.
	const maxAttempts = 3

	client := &http.Client{}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", getUserAgent())
	var contents []byte
	if err := retry.Function(ctx, func() error {
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("got non-success response: %s", resp.Status)
		}
		contents, err = io.ReadAll(resp.Body)
		return err
	}, "bootstrapping cipd binary", retry.AttemptsOpt(maxAttempts)); err != nil {
		log.Errorf(ctx, "error: failed to download cipd client: %v\n", err)
		return nil, err
	}
	return contents, nil
}

type packageACL struct {
	path   string
	access bool
}

func checkPackageACL(ctx context.Context, cipdPath, jsonDir string, c chan<- packageACL) {
	checkout := jiri.CheckoutFromContext(ctx)
	jsonFile, err := os.CreateTemp(jsonDir, "cipd*.json")
	if err != nil {
		log.Warningf(ctx, "Error while creating temporary file for cipd")
		c <- packageACL{path: cipdPath, access: false}
		return
	}
	jsonFileName := jsonFile.Name()
	jsonFile.Close()

	args := []string{"acl-check", "-reader", "-json-output", jsonFileName, cipdPath}
	log.Debugf(ctx, "Invoke cipd with %v", args)

	var stdoutBuf, stderrBuf bytes.Buffer
	// Return false if cipd cannot be executed or output jsonfile contains false.
	if err := runCommandWithRetry(ctx, func() *exec.Cmd {
		stdoutBuf.Reset()
		stderrBuf.Reset()
		command := osutil.CommandContext(ctx, checkout.CIPDPath(), args...)
		command.Stdout = &stdoutBuf
		command.Stderr = &stderrBuf
		return command
	}); err != nil {
		log.Debugf(ctx, "Error while executing cipd, err: %q, stderr: %q", err, stderrBuf.String())
		c <- packageACL{path: cipdPath, access: false}
		return
	}

	jsonData, err := os.ReadFile(jsonFileName)
	if err != nil {
		c <- packageACL{path: cipdPath, access: false}
		return
	}

	var result struct {
		Result bool `json:"result"`
	}
	if err := json.Unmarshal(jsonData, &result); err != nil {
		c <- packageACL{path: cipdPath, access: false}
		return
	}

	if !result.Result {
		c <- packageACL{path: cipdPath, access: false}
		return
	}

	// Package can be accessed.
	c <- packageACL{path: cipdPath, access: true}
}

// CheckPackageACL checks cipd's access to packages in map "pkgs". The package
// names in "pkgs" should have trailing '/' removed before calling this
// function. Results are cached on the context's run state (jiri.WithRunState)
// for the remainder of the command invocation.
func CheckPackageACL(ctx context.Context, pkgs map[string]bool) error {
	// Not declared as CheckPackageACL(ctx, pkgs map[*package.Package]bool)
	// due to import cycles. Package jiri/package imports jiri/cipd so here we cannot
	// import jiri/package.
	var unchecked []string
	for key := range pkgs {
		if access, ok := jiri.CIPDReadAccess(ctx, key); ok {
			pkgs[key] = access
		} else {
			unchecked = append(unchecked, key)
		}
	}
	if len(unchecked) == 0 {
		return nil
	}

	if err := Bootstrap(ctx); err != nil {
		return err
	}

	jsonDir, err := os.MkdirTemp("", "jiri_cipd")
	if err != nil {
		return err
	}
	defer os.RemoveAll(jsonDir)

	// Create a sufficiently large channel such that a below
	// serial execution would not block.
	c := make(chan packageACL, len(unchecked))
	for _, key := range unchecked {
		if cipdOS == "mac" {
			// On Mac, check package ACLs serially.
			// See https://g-issues.fuchsia.dev/issues/42069083 for details.
			checkPackageACL(ctx, key, jsonDir, c)
		} else {
			// Check package ACLs in parallel.
			go checkPackageACL(ctx, key, jsonDir, c)
		}
	}

	for range len(unchecked) {
		acl := <-c
		pkgs[acl.path] = acl.access
		// checkPackageACL reports access=false on subprocess failure; avoid
		// caching false negatives if the context was canceled.
		if ctx.Err() == nil {
			jiri.RecordCIPDReadAccess(ctx, acl.path, acl.access)
		}
	}
	return nil
}

// CheckLoggedIn checks cipd's user login information. It will return true
// if login information is found or return false if login information is not
// found.
func CheckLoggedIn(ctx context.Context) (bool, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := Bootstrap(ctx); err != nil {
		return false, err
	}
	args := []string{"auth-info"}
	var stdoutBuf, stderrBuf bytes.Buffer
	if err := runCommandWithRetry(ctx, func() *exec.Cmd {
		stdoutBuf.Reset()
		stderrBuf.Reset()
		command := osutil.CommandContext(ctx, checkout.CIPDPath(), args...)
		command.Stdout = &stdoutBuf
		command.Stderr = &stderrBuf
		return command
	}); err != nil {
		stdErrMsg := strings.TrimSpace(stderrBuf.String())
		log.Debugf(ctx, "Error happened while executing cipd, err: %q, stderr: %q", err, stdErrMsg)
		if err, ok := err.(*exec.ExitError); ok && err.ExitCode() == exitCodeNoValidToken {
			return false, nil
		}
		return false, fmt.Errorf("failed to check `cipd auth-info`: %w", err)
	}
	return true, nil
}

// Ensure runs cipd binary's ensure functionality over file. Fetched packages will be
// saved to projectRoot directory. Parameter timeout is in minutes.
func Ensure(ctx context.Context, file, projectRoot string, timeout uint) error {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := Bootstrap(ctx); err != nil {
		return err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Minute)
	defer cancel()
	args := []string{
		"ensure",
		"-ensure-file", file,
		"-root", projectRoot,
		"-max-threads", strconv.Itoa(checkout.CipdMaxThreads),
	}

	if log.FromContext(ctx).LoggerLevel <= log.WarningLevel {
		// If jiri is running with -quiet, use cipd's "warning" log-level.
		args = append(args, "-log-level", "warning")
	} else if log.FromContext(ctx).LoggerLevel >= log.DebugLevel {
		// If jiri is running with -v or louder, use cipd's "debug" log-level.
		args = append(args, "-log-level", "debug")
	}

	env := os.Environ()
	// Add User-Agent info for cipd
	env = append(env, "CIPD_HTTP_USER_AGENT_PREFIX="+getUserAgent())
	if !log.FromContext(ctx).IsProgressEnabled() {
		// Force CIPD to use the simple UI (without progress bars) when Jiri
		// progress bars are disabled. See
		// https://chromium.googlesource.com/infra/luci/luci-go/+/59c5d4cd5499a35251cad9e0bcad659766f0e411/cipd/client/cli/main.go#70
		env = append(env, "CIPD_SIMPLE_TERMINAL_UI=1")
	}

	log.Infof(ctx, "Fetching CIPD packages")
	log.Debugf(ctx, "Invoke cipd with %v", args)

	// Construct arguments and invoke cipd for ensure file
	err := runCommandWithRetry(ctx, func() *exec.Cmd {
		command := osutil.CommandContext(cmdCtx, checkout.CIPDPath(), args...)
		// Give it a chance to clean up when interrupted, but still kill it if it
		// doesn't exit, since the timeout should bound how long it runs.
		command.WaitDelay = 10 * time.Second
		command.Env = env
		command.Stdin = os.Stdin
		command.Stdout = os.Stdout
		command.Stderr = os.Stderr
		return command
	})
	// The command may exit cleanly when interrupted, which must
	// not count as success.
	if cmdCtx.Err() != nil {
		err = cmdCtx.Err()
	}
	return err
}

func EnsureFileVerify(ctx context.Context, file string) error {
	checkout := jiri.CheckoutFromContext(ctx)
	err := Bootstrap(ctx)
	if err != nil {
		return err
	}
	args := []string{
		"ensure-file-verify",
		"-ensure-file", file,
	}

	if (log.FromContext(ctx).LoggerLevel <= log.WarningLevel) || (!log.FromContext(ctx).IsProgressEnabled()) {
		// If jiri is running with -quiet or -show-progess=false, use cipd's "warning" log-level.
		args = append(args, "-log-level", "warning")
	} else if log.FromContext(ctx).LoggerLevel >= log.DebugLevel {
		// If jiri is running with -v or louder, use cipd's "debug" log-level.
		args = append(args, "-log-level", "debug")
	}

	task := log.FromContext(ctx).AddTaskMsg("Verifying CIPD ensure file")
	defer task.Done()
	log.Debugf(ctx, "Invoke cipd with %v", args)

	// Construct arguments and invoke cipd for ensure file
	var stdoutBuf, stderrBuf bytes.Buffer
	if err := runCommandWithRetry(ctx, func() *exec.Cmd {
		stdoutBuf.Reset()
		stderrBuf.Reset()
		command := osutil.CommandContext(ctx, checkout.CIPDPath(), args...)
		// Add User-Agent info for cipd
		command.Env = append(os.Environ(), "CIPD_HTTP_USER_AGENT_PREFIX="+getUserAgent())
		command.Stdin = os.Stdin
		command.Stdout = &stdoutBuf
		command.Stderr = &stderrBuf
		return command
	}); err != nil {
		log.Errorf(ctx, "`cipd ensure-file-verify` failed: stdout: %s\nstderr: %s", stdoutBuf.String(), stderrBuf.String())
		return cipdManifestInvalidErr
	}

	return nil
}

// CheckInstalled runs cipd puppet-check-updates with -disable-network to verify whether all packages
// specified in the ensure file are already installed in projectRoot without changes.
func CheckInstalled(ctx context.Context, file, projectRoot string) bool {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := Bootstrap(ctx); err != nil {
		return false
	}
	args := []string{
		"puppet-check-updates",
		"-disable-network",
		"-ensure-file", file,
		"-root", projectRoot,
		"-max-threads", strconv.Itoa(checkout.CipdMaxThreads),
		"-log-level", "warning",
	}
	env := os.Environ()
	env = append(env, "CIPD_HTTP_USER_AGENT_PREFIX="+getUserAgent())
	env = append(env, "CIPD_SIMPLE_TERMINAL_UI=1")

	cmdCtx, cancel := context.WithTimeout(ctx, 1*time.Minute)
	defer cancel()

	cmd := osutil.CommandContext(cmdCtx, checkout.CIPDPath(), args...)
	// Give it a chance to clean up when interrupted, but still kill it if it
	// doesn't exit, since the timeout should bound how long it runs.
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = env
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	err := cmd.Run()
	// In cipd puppet-check-updates, exit code 5 indicates that all packages are already up to date.
	if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 5 {
		return true
	}
	if err == nil {
		log.Debugf(ctx, "CIPD packages are not up to date")
		return false
	}
	log.Debugf(ctx, "CIPD check installed failed: %v, stderr: %s", err, stderrBuf.String())
	return false
}

// TODO: Using PackageLock in project package directly will cause an import
// cycle. Remove this type once we solve the this issue.

// PackageInstance describes package instance id information generated by cipd
// ensure-file-resolve. It is a copy of PackageLock type in project package.
type PackageInstance struct {
	PackageName string
	VersionTag  string
	InstanceID  string
}

// ResolveEnsureFile runs cipd binary's ensure-file-resolve functionality over
// file.  It returns a slice containing resolved packages and cipd instance ids.
func ResolveEnsureFile(ctx context.Context, file string) ([]PackageInstance, error) {
	checkout := jiri.CheckoutFromContext(ctx)
	if err := Bootstrap(ctx); err != nil {
		return nil, err
	}
	args := []string{"ensure-file-resolve", "-ensure-file", file, "-log-level", "warning"}
	log.Debugf(ctx, "Invoke cipd with %v", args)

	var stdoutBuf, stderrBuf bytes.Buffer
	if err := runCommandWithRetry(ctx, func() *exec.Cmd {
		stdoutBuf.Reset()
		stderrBuf.Reset()
		command := osutil.CommandContext(ctx, checkout.CIPDPath(), args...)
		command.Env = append(os.Environ(), "CIPD_HTTP_USER_AGENT_PREFIX="+getUserAgent())
		command.Stdin = os.Stdin
		command.Stdout = &stdoutBuf
		command.Stderr = &stderrBuf
		return command
	}); err != nil {
		log.Errorf(ctx, "cipd returned error: %v", stderrBuf.String())
		return nil, err
	}

	// cipd generates the version file in the same directory of the ensure file
	// if no error is returned
	versionFile := file[:len(file)-len(".ensure")] + ".version"
	defer os.Remove(versionFile)
	return parseVersions(versionFile)
}

func parseVersions(file string) ([]PackageInstance, error) {
	versionReader, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer versionReader.Close()
	versionScanner := bufio.NewScanner(versionReader)
	// An example cipd version looks like:
	// ==========================================================
	// # Do not modify manually. All changes will be overwritten.
	// fuchsia/clang/linux-amd64
	// 	git_revision:280fa3c2d2ddb0b5dcb31113c0b1c2259982b7e7
	// 	eRoGS8qgx370QAIRgLDmbhpdPey8ti47B2Z3LMzwcXQC
	//
	// fuchsia/clang/mac-amd64
	// 	git_revision:280fa3c2d2ddb0b5dcb31113c0b1c2259982b7e7
	// 	BQhlnpoWG081CyLzA0zB1vCr8YPdb2DO2jnYe3Lsw4oC
	// ===========================================================
	// Parse version file using DFA

	const (
		stWaitingPkg = "a package name"
		stWaitingVer = "a package version"
		stWaitingIID = "an instance ID"
		stWaitingNL  = "a new line"
	)

	state := stWaitingPkg
	pkg := ""
	ver := ""
	iid := ""
	lineNo := 0
	makeError := func(fmtStr string, args ...any) error {
		args = append([]any{lineNo}, args...)
		return fmt.Errorf("failed to parse versions file (line %d): "+fmtStr, args...)
	}
	output := make([]PackageInstance, 0)
	for versionScanner.Scan() {
		lineNo++
		line := strings.TrimSpace(versionScanner.Text())
		// Comments are grammatically insignificant (unlike empty lines), so skip
		// the completely.
		if len(line) > 0 && line[0] == '#' {
			continue
		}

		switch state {
		case stWaitingPkg:
			if line == "" {
				continue // can have more than one empty line between triples
			}
			pkg = line
			state = stWaitingVer

		case stWaitingVer:
			if line == "" {
				return nil, makeError("expecting a version name, not a new line")
			}
			ver = line
			state = stWaitingIID

		case stWaitingIID:
			if line == "" {
				return nil, makeError("expecting an instance ID, not a new line")
			}
			iid = line
			output = append(output, PackageInstance{pkg, ver, iid})
			pkg, ver, iid = "", "", ""
			state = stWaitingNL

		case stWaitingNL:
			if line == "" {
				state = stWaitingPkg
				continue
			}
			return nil, makeError("expecting an empty line between each version definition triple")
		}
	}
	return output, nil
}

// IsInstanceID reports whether version is a raw CIPD instance ID
// (either a legacy 40-character hex SHA1 ID, a 28-character base64url SHA1 ID,
// or a 44-character base64url SHA256 ID).
func IsInstanceID(version string) bool {
	if strings.Contains(version, ":") {
		return false
	}
	if len(version) == 40 && hexMatcher.MatchString(version) {
		return true
	}
	if len(version) == 28 || len(version) == 44 {
		if _, err := base64.RawURLEncoding.Strict().DecodeString(version); err == nil {
			return true
		}
	}
	return false
}

// CheckFloatingRefs determines if pkgs contains a floating ref which shouldn't
// be used normally.
//
// Note that CIPD versions can either be:
//   - A legacy InstanceID (40 hex chars)
//   - A modern InstanceID (>28 chars, base64 encoded)
//   - A tag (contains ':')
//   - A ref
//
// Technically, there are additional semantic checks for modern InstanceID
// decoding (see
// https://pkg.go.dev/go.chromium.org/luci/cipd/common#ValidateInstanceID).
//
// However, for the purpose of this function, we only care about finding likely
// refs, so we use heuristics to approximate the fuller parsing without needing
// to invoke the cipd binary.
//
// A previous version of this code used `cipd describe` and then checked to see
// if the VersionTag was present in the Refs field of the returned JSON.
// Under the hood this makes an incredibly expensive RPC to CIPD and was
// dominating the database read costs there.
func CheckFloatingRefs(pkgs map[PackageInstance]bool) {
	for k := range pkgs {
		switch {
		case strings.Contains(k.VersionTag, ":"):
			// it's a tag, not floating
		case len(k.VersionTag) == 40 && hexMatcher.MatchString(k.VersionTag):
			// legacy InstanceID
		case !pkgRefMatcher.MatchString(k.VersionTag):
			// not a valid ref
		default:
			_, err := base64.RawURLEncoding.DecodeString(k.VersionTag)
			if err == nil {
				// we assume it's a modern InstanceID
			} else {
				// we assume it's a ref
				pkgs[k] = true
			}
		}
	}
}

// Platform contains the parameters for a "${platform}" template.
// The string value can be obtained by calling String().
type Platform struct {
	// OS defines the operating system of this platform. It can be any OS
	// supported by golang.
	OS string
	// Arch defines the CPU architecture of this platform. It can be any
	// architecture supported by golang.
	Arch string
}

// NewPlatform parses a platform string into Platform struct.
func NewPlatform(s string) (Platform, error) {
	fields := strings.Split(s, "-")
	if len(fields) != 2 {
		return Platform{"", ""}, fmt.Errorf("illegal platform %q", s)
	}
	return Platform{fields[0], fields[1]}, nil
}

// String generates a string represents the Platform in "OS"-"Arch" form.
func (p Platform) String() string {
	return p.OS + "-" + p.Arch
}

// Resolver returns an Resolver populated with p's fields.
func (p Platform) Resolver() Resolver {
	return Resolver{
		"os":       p.OS,
		"arch":     p.Arch,
		"platform": p.String(),
	}
}

// Resolver is a mapping of simple string substitutions which is used to
// resolve cipd package name templates. For example:
//
//	ex, err := template.Resolver{
//	  "platform": "mac-amd64"
//	}.Resolve("foo/${platform}")
//
// `ex` would be "foo/mac-amd64".
type Resolver map[string]string

// Resolve applies package template resolution rules to the package template,
//
// If err == ErrSkipTemplate, that means that this template does not apply to
// this os/arch combination and should be skipped.
//
// The resolution rules are as follows:
//   - "some text" will pass through unchanged
//   - "${variable}" will directly substitute the given variable
//   - "${variable=val1,val2}" will substitute the given variable, if its value
//     matches one of the values in the list of values. If the current value
//     does not match, this returns ErrSkipTemplate.
//
// Attempting to resolve an unknown variable is an error.
// After resolution, any lingering '$' in the template is an error.
func (t Resolver) Resolve(template string) (pkg string, err error) {
	skip := false

	pkg = templateRE.ReplaceAllStringFunc(template, func(parm string) string {
		// ${...}
		contents := parm[2 : len(parm)-1]

		varNameValues := strings.SplitN(contents, "=", 2)
		if len(varNameValues) == 1 {
			// ${varName}
			if value, ok := t[varNameValues[0]]; ok {
				return value
			}

			err = fmt.Errorf("unknown variable in ${%s}", contents)
		}

		// ${varName=value,value}
		ourValue, ok := t[varNameValues[0]]
		if !ok {
			err = fmt.Errorf("unknown variable %q", parm)
			return parm
		}

		if slices.Contains(strings.Split(varNameValues[1], ","), ourValue) {
			return ourValue
		}
		skip = true
		return parm
	})
	if skip {
		err = ErrSkipTemplate
	}
	if err == nil && strings.ContainsRune(pkg, '$') {
		err = fmt.Errorf("unable to process some variables in %q", template)
	}
	return
}

// ResolvePlatforms method resolves a cipdPath that contains templates such as
// ${platform} into concrete full paths. It might return an empty slice if
// platforms do not match the requirements in cipdPath.
func ResolvePlatforms(cipdPath string, platforms []Platform) ([]string, error) {
	output := make([]string, 0)
	if !IsPlatformSpecific(cipdPath) {
		output = append(output, cipdPath)
		return output, nil
	}

	for _, plat := range platforms {
		pkg, err := plat.Resolver().Resolve(cipdPath)
		if err == ErrSkipTemplate {
			continue
		}
		if err != nil {
			return nil, err
		}
		output = append(output, pkg)
	}
	return output, nil
}

// Decl method resolves a cipdPath that contains ${platform}, ${os}, ${arch}
// with information in platforms. Unlike the ResolvePlatforms method which
// returns a list of resolved cipd paths, the Decl method only returns a
// single path containing all platforms. For example, if platforms contain
// "linux-amd64" and "linux-arm64", ${platform} will be replaced to
// ${platform=linux-amd64,linux-arm64}. This is a workaround for a limitation
// in 'cipd ensure-file-resolve' which requires the header of '.ensure' file
// to contain all available platforms. But in some cases, a package may miss
// a particular platform, which will cause a crash on this cipd command. By
// explicitly list all supporting platforms in the cipdPath, we can avoid
// crashing cipd.
func Decl(cipdPath string, platforms []Platform) (string, error) {
	if !IsPlatformSpecific(cipdPath) || len(platforms) == 0 {
		return cipdPath, nil
	}

	osMap := make(map[string]bool)
	platMap := make(map[string]bool)
	archMap := make(map[string]bool)

	replacedOS := "${os="
	replacedArch := "${arch="
	replacedPlat := "${platform="

	for _, plat := range platforms {
		if _, ok := osMap[plat.OS]; !ok {
			replacedOS += plat.OS + ","
			osMap[plat.OS] = true
		}
		if _, ok := archMap[plat.Arch]; !ok {
			replacedArch += plat.Arch + ","
			archMap[plat.Arch] = true
		}
		if _, ok := platMap[plat.String()]; !ok {
			replacedPlat += plat.String() + ","
			platMap[plat.String()] = true
		}
	}
	replacedOS = replacedOS[:len(replacedOS)-1] + "}"
	replacedArch = replacedArch[:len(replacedArch)-1] + "}"
	replacedPlat = replacedPlat[:len(replacedPlat)-1] + "}"

	cipdPath = strings.Replace(cipdPath, "${os}", replacedOS, -1)
	cipdPath = strings.Replace(cipdPath, "${arch}", replacedArch, -1)
	cipdPath = strings.Replace(cipdPath, "${platform}", replacedPlat, -1)
	return cipdPath, nil
}

// IsPlatformSpecific checks if template usages such as "${platform}" exist in
// cipdPath. If they exist, this function will return true. Otherwise it returns
// false.
func IsPlatformSpecific(cipdPath string) bool {
	return templateRE.MatchString(cipdPath)
}

// DefaultPlatforms returns a slice of Platform objects that are currently
// validated by jiri.
func DefaultPlatforms() []Platform {
	return []Platform{
		{"linux", "amd64"},
		{"mac", "amd64"},
	}
}

func runCommandWithRetry(ctx context.Context, cmdFn func() *exec.Cmd) error {
	var err error
	for i := range 5 {
		cmd := cmdFn()
		err = cmd.Run()
		if err == nil {
			return nil
		}
		// ETXTBSY (text file busy) can happen transiently immediately after
		// bootstrap/write on some environments (e.g. tmpfs, or when antivirus
		// scanners hold a lock on the newly written binary).
		if errors.Is(err, syscall.ETXTBSY) {
			log.Warningf(ctx, "cipd binary busy, retrying... (%d/5)", i+1)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		return err
	}
	return err
}
