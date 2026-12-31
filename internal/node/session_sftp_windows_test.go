//go:build windows

package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/sys/windows"
)

func toForwardSlashDrive(p string) string {
	return strings.ReplaceAll(p, `\`, `/`)
}

func toLeadingSlashDrive(p string) string {
	return "/" + toForwardSlashDrive(p)
}

func TestWindowsSFTPDrivePathsAndSecurityRejections(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	outside := t.TempDir()

	srv, k := newAuthedServer(t, "")
	srv.sftpHome = home
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	defer sc.Close()

	// 1. Relative paths resolve under home.
	t.Run("relative_under_home", func(t *testing.T) {
		wd, err := sc.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		wantWD := toLeadingSlashDrive(home)
		if !strings.EqualFold(wd, wantWD) {
			t.Fatalf("Getwd() = %q, want %q", wd, wantWD)
		}

		if err := sc.Mkdir("relsub"); err != nil {
			t.Fatalf("Mkdir relsub: %v", err)
		}
		f, err := sc.Create(`relsub\hello.txt`)
		if err != nil {
			t.Fatalf("Create relative backslash path: %v", err)
		}
		if _, err := io.WriteString(f, "rel-body"); err != nil {
			_ = f.Close()
			t.Fatalf("Write: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		rf, err := sc.Open("relsub/hello.txt")
		if err != nil {
			t.Fatalf("Open relative forward path: %v", err)
		}
		got, err := io.ReadAll(rf)
		_ = rf.Close()
		if err != nil || string(got) != "rel-body" {
			t.Fatalf("read relative = %q, %v; want rel-body", got, err)
		}

		if err := sc.Rename("relsub/hello.txt", `relsub\moved.txt`); err != nil {
			t.Fatalf("Rename relative: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, "relsub", "moved.txt")); err != nil {
			t.Fatalf("expected renamed file under home: %v", err)
		}
	})

	// Exercise stat, read, write, mkdir, rename, and RealPath for all three
	// absolute drive-letter spellings: C:/..., C:\..., and /C:/....
	exerciseDriveDir := func(t *testing.T, baseNative string) {
		t.Helper()
		forms := []struct {
			name string
			fmt  func(native string) string
		}{
			{name: "forward_slash", fmt: toForwardSlashDrive},
			{name: "backslash", fmt: func(p string) string { return p }},
			{name: "leading_slash", fmt: toLeadingSlashDrive},
		}

		for _, form := range forms {
			t.Run(form.name, func(t *testing.T) {
				subNative := filepath.Join(baseNative, "case-"+form.name)
				subRemote := form.fmt(subNative)

				if err := sc.Mkdir(subRemote); err != nil {
					t.Fatalf("Mkdir(%q): %v", subRemote, err)
				}
				fi, err := sc.Stat(subRemote)
				if err != nil || !fi.IsDir() {
					t.Fatalf("Stat(%q): fi=%v err=%v", subRemote, fi, err)
				}

				fileNative := filepath.Join(subNative, "data.txt")
				fileRemote := form.fmt(fileNative)
				payload := "payload-" + form.name

				wf, err := sc.Create(fileRemote)
				if err != nil {
					t.Fatalf("Create(%q): %v", fileRemote, err)
				}
				if _, err := io.WriteString(wf, payload); err != nil {
					_ = wf.Close()
					t.Fatalf("Write(%q): %v", fileRemote, err)
				}
				if err := wf.Close(); err != nil {
					t.Fatalf("Close(%q): %v", fileRemote, err)
				}

				rf, err := sc.Open(fileRemote)
				if err != nil {
					t.Fatalf("Open(%q): %v", fileRemote, err)
				}
				got, err := io.ReadAll(rf)
				_ = rf.Close()
				if err != nil || string(got) != payload {
					t.Fatalf("Read(%q) = %q, %v; want %q", fileRemote, got, err, payload)
				}

				rp, err := sc.RealPath(fileRemote)
				if err != nil {
					t.Fatalf("RealPath(%q): %v", fileRemote, err)
				}
				wantRP := toLeadingSlashDrive(fileNative)
				if !strings.EqualFold(rp, wantRP) {
					t.Fatalf("RealPath(%q) = %q, want %q", fileRemote, rp, wantRP)
				}

				dstNative := filepath.Join(subNative, "renamed.txt")
				dstRemote := form.fmt(dstNative)
				if err := sc.Rename(fileRemote, dstRemote); err != nil {
					t.Fatalf("Rename(%q, %q): %v", fileRemote, dstRemote, err)
				}
				if _, err := sc.Stat(dstRemote); err != nil {
					t.Fatalf("Stat renamed(%q): %v", dstRemote, err)
				}
				if b, err := os.ReadFile(dstNative); err != nil || string(b) != payload {
					t.Fatalf("host ReadFile(%q) = %q, %v; want %q", dstNative, b, err, payload)
				}
			})
		}
	}

	// 2. Primary drive absolute paths outside home (C:/..., C:\..., /C:/...).
	t.Run("absolute_primary_drive", func(t *testing.T) {
		exerciseDriveDir(t, outside)
	})

	// 3. Secondary drive syntax (RealPath + live cross-drive I/O via temporary subst drive).
	t.Run("secondary_drive_syntax", func(t *testing.T) {
		for _, in := range []string{"D:/sub/file.txt", `D:\sub\file.txt`, "/D:/sub/file.txt"} {
			got, err := sc.RealPath(in)
			if err != nil {
				t.Fatalf("RealPath(%q): %v", in, err)
			}
			if got != "/D:/sub/file.txt" {
				t.Fatalf("RealPath(%q) = %q, want /D:/sub/file.txt", in, got)
			}
		}

		// Map an unused drive letter to a temp directory via subst so we also
		// exercise real cross-drive stat/read/write/mkdir/rename/RealPath I/O.
		substTarget := t.TempDir()
		var mappedDrive string
		for letter := byte('Z'); letter >= 'H'; letter-- {
			drive := fmt.Sprintf("%c:", letter)
			if _, err := os.Stat(drive + `\`); err == nil {
				continue
			}
			if err := exec.Command("subst", drive, substTarget).Run(); err == nil {
				mappedDrive = drive
				t.Cleanup(func() {
					_ = exec.Command("subst", drive, "/D").Run()
				})
				break
			}
		}
		if mappedDrive == "" {
			t.Skip("no free drive letter available for subst secondary-drive I/O test")
		}
		exerciseDriveDir(t, mappedDrive+`\`)
	})

	// 4. UNC, Win32/NT device namespace (including traversal-obfuscated forms),
	// reserved DOS device names, and NTFS ADS must all be explicitly rejected.
	t.Run("reject_unc_and_device_paths", func(t *testing.T) {
		blocked := []string{
			`\\server\share\file`,
			`//server/share/file`,
			`/\\server\share\file`,
			`/\server\share\file`,
			`\\?\C:\foo`,
			`\\.\pipe\foo`,
			`//./NUL`,
			`//?/C:/foo`,
			`\??\C:\foo`,
			`/./??/UNC/127.0.0.1/c$/Windows/win.ini`,
			`/a/../??/pipe/openssh-ssh-agent`,
			`/./??/GLOBALROOT/Device/Null`,
			`/./??/C:/Windows/win.ini`,
			`\.\??\C:\Windows\win.ini`,
			`NUL`,
			`CON`,
			`CONIN$`,
			`sub/NUL.txt`,
			`file.txt:ads`,
		}
		for _, bad := range blocked {
			t.Run(bad, func(t *testing.T) {
				if _, err := sc.Stat(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Stat(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if _, err := sc.Open(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Open(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if _, err := sc.Create(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Create(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if err := sc.Mkdir(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Mkdir(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if err := sc.Remove(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Remove(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if _, err := sc.RealPath(bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("RealPath(%q) err = %v, want os.ErrPermission", bad, err)
				}
				if err := sc.Rename(bad, "ok.txt"); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Rename(%q, ok.txt) err = %v, want os.ErrPermission", bad, err)
				}
				if err := sc.Rename("ok.txt", bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("Rename(ok.txt, %q) err = %v, want os.ErrPermission", bad, err)
				}
				if err := sc.PosixRename("ok.txt", bad); !errors.Is(err, os.ErrPermission) {
					t.Errorf("PosixRename(ok.txt, %q) err = %v, want os.ErrPermission", bad, err)
				}
			})
		}

		// Confirm the SFTP session itself remains completely healthy after rejections.
		if _, err := sc.Getwd(); err != nil {
			t.Fatalf("Getwd after rejected paths: %v", err)
		}
	})

	// 5. Single-leading-slash paths ("/", "/...") resolve against home's drive letter.
	t.Run("single_root_resolves_to_home_drive", func(t *testing.T) {
		wantDriveRoot, err := sc.RealPath(home[:2] + "/")
		if err != nil {
			t.Fatalf("RealPath(%s/): %v", home[:2], err)
		}
		rp, err := sc.RealPath("/")
		if err != nil {
			t.Fatalf("RealPath(/): %v", err)
		}
		if !strings.EqualFold(rp, wantDriveRoot) {
			t.Fatalf("RealPath(/) = %q, want %q", rp, wantDriveRoot)
		}
		fi, err := sc.Stat("/")
		if err != nil || !fi.IsDir() {
			t.Fatalf("Stat(/) = (%v, %v), want directory", fi, err)
		}
		homeNoDrive := strings.ReplaceAll(home[2:], `\`, `/`)
		rpHome, err := sc.RealPath(homeNoDrive)
		if err != nil {
			t.Fatalf("RealPath(%q): %v", homeNoDrive, err)
		}
		wantHome := toLeadingSlashDrive(home)
		if !strings.EqualFold(rpHome, wantHome) {
			t.Fatalf("RealPath(%q) = %q, want %q", homeNoDrive, rpHome, wantHome)
		}
	})

	// 6. Live Named Pipe bypass check: even with an active local Win32 Named Pipe
	// listening, traversal-obfuscated /./??/pipe/... and GLOBALROOT paths must be
	// rejected with os.ErrPermission before reaching CreateFileW.
	t.Run("reject_live_named_pipe_nt_bypass", func(t *testing.T) {
		pipeName := fmt.Sprintf("tunn-sftp-sec-test-%d-%d", os.Getpid(), time.Now().UnixNano())
		fullPipe := `\\.\pipe\` + pipeName
		pPtr, err := windows.UTF16PtrFromString(fullPipe)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateNamedPipe(
			pPtr,
			windows.PIPE_ACCESS_OUTBOUND,
			windows.PIPE_TYPE_BYTE|windows.PIPE_NOWAIT,
			1,
			512,
			512,
			0,
			nil,
		)
		if err != nil {
			t.Skipf("CreateNamedPipe(%q) unavailable: %v", fullPipe, err)
		}
		t.Cleanup(func() { _ = windows.CloseHandle(h) })

		for _, bypass := range []string{
			fullPipe,
			`/./??/pipe/` + pipeName,
			`/a/../??/pipe/` + pipeName,
			`/a/../??/GLOBALROOT/Device/NamedPipe/` + pipeName,
		} {
			if _, err := sc.Open(bypass); !errors.Is(err, os.ErrPermission) {
				t.Errorf("Open(%q) err = %v, want os.ErrPermission", bypass, err)
			}
		}
	})
}

func TestWindowsSFTPDisconnectReleasesNTFSFileLock(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	srv, k := newAuthedServer(t, "")
	srv.sftpHome = home
	srv.sftpDisconnectGrace = 500 * time.Millisecond
	startNodeListener(t, srv)

	tr := newResumeTestTransport(srv)
	probeCh := make(chan struct{}, 1)
	cl := dialSSHOverResume(t, srv, tr, k, probeCh)

	sc, err := sftp.NewClient(cl)
	if err != nil {
		t.Fatalf("sftp.NewClient: %v", err)
	}
	// Close the underlying SSH client before sc.Close() so cleanup never blocks
	// waiting for an SFTP channel EOF while the resumable transport is offline.
	t.Cleanup(func() {
		_ = cl.Close()
		_ = sc.Close()
	})

	f, err := sc.Create("ntfs-locked.bin")
	if err != nil {
		t.Fatalf("sftp Create: %v", err)
	}
	if _, err := f.Write([]byte("in-flight-upload")); err != nil {
		t.Fatalf("sftp Write: %v", err)
	}

	targetPath := filepath.Join(home, "ntfs-locked.bin")
	tmpPath := filepath.Join(home, "ntfs-replacement.tmp")
	if err := os.WriteFile(tmpPath, []byte("atomic-replace"), 0o644); err != nil {
		t.Fatalf("write tmpPath: %v", err)
	}

	// Prove NTFS actually blocks atomic replace while the SFTP file handle is open.
	if err := os.Rename(tmpPath, targetPath); err == nil {
		t.Fatal("expected NTFS atomic rename onto open SFTP upload target to fail before disconnect timeout")
	}

	// Cut transport and keep it offline: the SFTP disconnect timer must close
	// the handle after 500ms (not 15m) so delete, recreate, and atomic rename
	// onto the exact same filename all succeed immediately.
	tr.setOffline(true)
	tr.cut()

	eventually(t, 5*time.Second, "NTFS handle released after SFTP disconnect grace", func() bool {
		if err := os.Remove(targetPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err := os.WriteFile(targetPath, []byte("recreated"), 0o644); err != nil {
			return false
		}
		if err := os.WriteFile(tmpPath, []byte("atomic-replace"), 0o644); err != nil {
			return false
		}
		return os.Rename(tmpPath, targetPath) == nil
	})

	got, err := os.ReadFile(targetPath)
	if err != nil || string(got) != "atomic-replace" {
		t.Fatalf("final file = %q, %v; want atomic-replace", got, err)
	}
}
