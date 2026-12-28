package extract

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const pdfTimeout = 20 * time.Second

// The limits keep a hostile file from taking the server's memory or CPU.
const pdfCommand = `ulimit -v 524288 && ulimit -t 20 && exec "$0" -q -enc UTF-8 - -`

// pdfText runs pdftotext in its own process, without the server's environment.
func pdfText(ctx context.Context, data []byte) (string, error) {
	binary, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", ErrUnavailable
	}
	runCtx, cancel := context.WithTimeout(ctx, pdfTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "/bin/sh", "-c", pdfCommand, binary)
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.Stdin = bytes.NewReader(data)
	cmd.WaitDelay = time.Second
	out := &cappedBuffer{stop: cancel}
	cmd.Stdout = out
	err = cmd.Run()
	switch {
	case out.full:
		return "", ErrTooLarge
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		return "", ErrUnreadable
	}

	var text textBuilder
	pages := strings.Split(strings.TrimSuffix(out.String(), "\f"), "\f")
	for i, page := range pages {
		page = strings.TrimSpace(page)
		if page != "" {
			text.add(fmt.Sprintf("[Page %d]\n%s\n\n", i+1, page))
		}
	}
	return text.result()
}

type cappedBuffer struct {
	bytes.Buffer
	stop context.CancelFunc
	full bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxText {
		b.full = true
		b.stop()
		return 0, ErrTooLarge
	}
	return b.Buffer.Write(p)
}
