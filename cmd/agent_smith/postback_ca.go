package main

import (
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/RewstApp/agent-smith-go/internal/agent"
	"github.com/hashicorp/go-hclog"
)

// maxPostbackCAFileSize bounds what --postback-ca-file reads. The file is
// saved into config.json, and a whole system trust store is a few hundred
// KiB, so a larger one is the wrong file.
const maxPostbackCAFileSize int64 = 1024 * 1024

const postbackCAFileFlag = "postback-ca-file"

// postbackCAFlag is --postback-ca-file (sc-143993), shared by config and
// update modes: the file's certificates replace postback_ca_pem when the flag
// is Provided, and an empty file clears it. The file is read once, while the
// command line is checked, so a file the agent refuses changes nothing, and
// the installed service never depends on it.
type postbackCAFlag struct {
	path     string
	Provided bool
	// PEM is the value to save and LeftOut how many of the file's blocks are
	// not in it (agent.NormalizePostbackCA).
	PEM     string
	LeftOut int
}

func (f *postbackCAFlag) bind(fs *flag.FlagSet) {
	fs.StringVar(
		&f.path,
		postbackCAFileFlag,
		"",
		"File of PEM certificates the result postback trusts on top of the system trust store, "+
			"for a results server behind a private CA; saved as postback_ca_pem, so the file is "+
			"not needed afterwards; an empty file clears a saved value",
	)
}

// load reads the file when the flag was given.
func (f *postbackCAFlag) load(fs *flag.FlagSet) error {
	f.Provided = flagProvided(fs, postbackCAFileFlag)
	if !f.Provided {
		return nil
	}
	if strings.TrimSpace(f.path) == "" {
		// Most likely an unset variable in a script. Dropping the CA over it
		// would stop the results, so clearing takes a file that is empty.
		return errors.New(
			postbackCAFileFlag + " names no file; to clear a saved postback_ca_pem, give an empty file",
		)
	}
	content, err := readPostbackCAFile(f.path)
	if err != nil {
		return fmt.Errorf("%s: %w", postbackCAFileFlag, err)
	}
	f.PEM, f.LeftOut, err = agent.NormalizePostbackCA(content)
	if err != nil {
		return fmt.Errorf("%s %s: %w", postbackCAFileFlag, f.path, err)
	}
	return nil
}

func readPostbackCAFile(path string) (string, error) {
	//nolint:gosec // G304: --postback-ca-file names a file the operator running the command chose
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, maxPostbackCAFileSize+1))
	if err != nil {
		return "", err
	}
	if int64(len(content)) > maxPostbackCAFileSize {
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxPostbackCAFileSize)
	}
	return string(content), nil
}

// warnPostbackCALeftOut reports the blocks that did not make it into the
// saved postback_ca_pem.
func warnPostbackCALeftOut(logger hclog.Logger, leftOut int) {
	if leftOut == 0 {
		return
	}
	logger.Warn(
		"Some of postback_ca_pem is not a certificate the agent can read and is left out; "+
			"check that the CA you need is not among it",
		"blocks_left_out", leftOut,
	)
}

// postbackRoots is what the service's postback client verifies the results
// server against (sc-143993): the system trust store plus the saved
// postback_ca_pem, or nil - the system store alone - when there is none or,
// with one Error, when the saved value is invalid. The pool is built once, at
// start: --update is the only thing that changes the value, and it restarts
// the service.
func postbackRoots(device agent.Device, logger hclog.Logger) *x509.CertPool {
	roots, err := device.PostbackRootCAs()
	if err != nil {
		logger.Error(
			"Ignoring the configured postback_ca_pem; verifying the postback against the system trust store alone",
			"error",
			err,
		)
		return nil
	}
	if roots != nil {
		logger.Info("The postback trusts postback_ca_pem on top of the system trust store")
	}
	return roots
}
