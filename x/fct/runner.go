package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// Runner abstracts external command execution for testing without real SSH or shells.
type Runner interface {
	Run(ctx context.Context, name string, args []string, env []string) (stdout, stderr string, err error)
	RunShell(ctx context.Context, cmdStr string, env []string) (stdout, stderr string, err error)
	RunPipeline(ctx context.Context, firstName string, firstArgs []string, secondName string, secondArgs []string) error
}

type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args []string, env []string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func (ExecRunner) RunShell(ctx context.Context, cmdStr string, env []string) (string, string, error) {
	return (ExecRunner{}).Run(ctx, "sh", []string{"-c", cmdStr}, env)
}

func (ExecRunner) RunPipeline(ctx context.Context, firstName string, firstArgs []string, secondName string, secondArgs []string) error {
	pr, pw := io.Pipe()
	c1 := exec.CommandContext(ctx, firstName, firstArgs...)
	c2 := exec.CommandContext(ctx, secondName, secondArgs...)

	var errBuf1, errBuf2 bytes.Buffer
	c1.Stdout = pw
	c1.Stderr = &errBuf1
	c2.Stdin = pr
	c2.Stderr = &errBuf2

	if err := c1.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("start %s: %w", firstName, err)
	}
	if err := c2.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		_ = c1.Wait()
		return fmt.Errorf("start %s: %w", secondName, err)
	}

	errCh := make(chan error, 1)
	go func() {
		err := c1.Wait()
		_ = pw.Close()
		errCh <- err
	}()

	err2 := c2.Wait()
	_ = pr.Close()
	err1 := <-errCh

	if err1 != nil {
		return fmt.Errorf("%s failed: %w (stderr: %s)", firstName, err1, bytes.TrimSpace(errBuf1.Bytes()))
	}
	if err2 != nil {
		return fmt.Errorf("%s failed: %w (stderr: %s)", secondName, err2, bytes.TrimSpace(errBuf2.Bytes()))
	}
	return nil
}
