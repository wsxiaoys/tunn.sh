import { describe, expect, it } from "vitest";

import { SftpError, type Sftp } from "../src/net/sftp";
import { UPLOADS_FALLBACK, saveUpload, sweepUploads, uploadsRoot } from "../src/net/uploads";

interface Entry {
  name: string;
  dir: boolean;
  mtime?: number;
}

/** Records the SFTP calls the upload helpers make; no real session. */
class FakeSftp {
  dirs: string[] = [];
  chmodded: Record<string, number> = {};
  written: Record<string, number> = {};
  removed: string[] = [];
  entries: Record<string, Entry[]>;

  constructor(entries: Record<string, Entry[]> = {}) {
    this.entries = entries;
  }

  async mkdir(p: string) {
    if (this.dirs.includes(p) || p in this.entries) throw new SftpError("exists", 4);
    this.dirs.push(p);
  }

  async chmod(p: string, perms: number) {
    this.chmodded[p] = perms;
  }

  async stat(_p: string) {
    return {};
  }

  async list(p: string): Promise<Entry[]> {
    return this.entries[p] ?? [];
  }

  async remove(p: string) {
    this.removed.push(p);
  }

  async write(p: string, b: Blob) {
    this.written[p] = b.size;
  }

  async realpath(p: string) {
    return p;
  }
}

const sftpOf = (f: FakeSftp) => f as unknown as Sftp;

const named = (name: string) => Object.assign(new Blob([new Uint8Array([1, 2, 3])]), { name });

describe("uploadsRoot", () => {
  it("uses the node-advertised uploads root when present", () => {
    expect(uploadsRoot("/srv/data/tunn.sh/uploads")).toBe("/srv/data/tunn.sh/uploads");
    expect(uploadsRoot("  /x/uploads  ")).toBe("/x/uploads");
  });

  it("falls back to the XDG data default when the node advertises none", () => {
    expect(UPLOADS_FALLBACK).toBe(".local/share/tunn.sh/uploads");
    expect(uploadsRoot(undefined)).toBe(UPLOADS_FALLBACK);
    expect(uploadsRoot("")).toBe(UPLOADS_FALLBACK);
  });
});

describe("saveUpload", () => {
  it("creates the whole absolute chain of an advertised root and writes there", async () => {
    const fake = new FakeSftp();
    const root = uploadsRoot("/srv/data/tunn.sh/uploads");

    const path = await saveUpload(sftpOf(fake), root, named("shot.png"));

    expect(fake.dirs).toEqual([
      "/srv",
      "/srv/data",
      "/srv/data/tunn.sh",
      "/srv/data/tunn.sh/uploads",
    ]);
    expect(fake.chmodded["/srv/data/tunn.sh/uploads"]).toBe(0o700);
    expect(Object.keys(fake.written)).toEqual([path]);
    expect(path.startsWith("/srv/data/tunn.sh/uploads/")).toBe(true);
    expect(path.endsWith("-shot.png")).toBe(true);
  });

  it("uses the relative XDG fallback when the node advertises none", async () => {
    const fake = new FakeSftp();

    const path = await saveUpload(sftpOf(fake), uploadsRoot(undefined), named("shot.png"));

    expect(fake.dirs).toEqual([
      ".local",
      ".local/share",
      ".local/share/tunn.sh",
      ".local/share/tunn.sh/uploads",
    ]);
    expect(path.startsWith(".local/share/tunn.sh/uploads/")).toBe(true);
  });
});

describe("sweepUploads", () => {
  it("removes a week-or-older file from the node-advertised root", async () => {
    const root = uploadsRoot("/srv/data/tunn.sh/uploads");
    const fake = new FakeSftp({
      [root]: [
        { name: "old.png", dir: false, mtime: 1000 },
        { name: "fresh.png", dir: false, mtime: 9_900_000 },
        { name: "sub", dir: true, mtime: 1000 },
      ],
    });

    await sweepUploads(sftpOf(fake), root, 10_000_000_000);

    expect(fake.removed).toEqual([`${root}/old.png`]);
  });
});
