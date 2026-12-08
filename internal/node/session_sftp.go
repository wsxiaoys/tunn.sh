package node

import (
	"errors"
	"io"
	"os"

	"github.com/pkg/sftp"
)

func (s *session) sftp() {
	defer close(s.done)
	// sftp closes its conn when done; keep the channel open until we've
	// sent the exit status.
	if err := serveSFTP(noClose{s.ch}); err != nil {
		s.exit(1)
		return
	}
	s.exit(0)
}

// serveSFTP serves one SFTP session on rw, from the home directory, until
// the client goes away. Both `sftp -J` and the web app's files come here.
func serveSFTP(rw io.ReadWriteCloser) error {
	opts := []sftp.ServerOption{}
	if home, err := os.UserHomeDir(); err == nil {
		opts = append(opts, sftp.WithServerWorkingDirectory(home))
	}
	srv, err := sftp.NewServer(rw, opts...)
	if err != nil {
		return err
	}
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

type noClose struct{ io.ReadWriter }

func (noClose) Close() error { return nil }
