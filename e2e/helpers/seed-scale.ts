import { spawn, type ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { EXAMPLE_PHOTOS_DIR } from './fixtures';
import { syncLibraryViaAPI, type RunningTestServer } from './server';

function getFreePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      if (!addr || typeof addr === 'string') {
        srv.close(() => reject(new Error('failed to resolve ephemeral port')));
        return;
      }
      const { port } = addr;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
  });
}

async function waitForHealth(baseUrl: string, proc: ChildProcess, logs: () => string): Promise<void> {
  const deadline = performance.now() + 30_000;
  while (performance.now() < deadline) {
    if (proc.exitCode !== null) {
      throw new Error(`phototracker exited early with code ${proc.exitCode}\n${logs()}`);
    }
    try {
      const res = await fetch(`${baseUrl}/api/v1/health`);
      if (res.ok) {
        return;
      }
    } catch {
      // Server not listening yet.
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(`Timed out waiting for ${baseUrl}/api/v1/health\n${logs()}`);
}

/**
 * Splits a valid JPEG right before its final EOI marker (0xFF 0xD9) so
 * unique JPEG comment markers (0xFF 0xFE) can be injected cleanly per file.
 */
function loadJpegTemplateParts(): { prefix: Buffer; suffix: Buffer } {
  const raw = fs.readFileSync(path.join(EXAMPLE_PHOTOS_DIR, '2026/City/Street_Cafe.jpg'));
  for (let i = raw.length - 2; i >= 2; i -= 1) {
    if (raw[i] === 0xff && raw[i + 1] === 0xd9) {
      return { prefix: raw.subarray(0, i), suffix: raw.subarray(i) };
    }
  }
  return { prefix: raw, suffix: Buffer.from([0xff, 0xd9]) };
}

function buildUniqueJpeg(prefix: Buffer, suffix: Buffer, index: number): Buffer {
  const comment = Buffer.from(`scale-${index}`, 'ascii');
  const markerLen = comment.length + 2;
  const header = Buffer.from([0xff, 0xfe, (markerLen >> 8) & 0xff, markerLen & 0xff]);
  return Buffer.concat([prefix, header, comment, suffix]);
}

export function seedScaleLibrary(libraryDir: string, photoCount = 1200): void {
  const { prefix, suffix } = loadJpegTemplateParts();
  const folderCount = 10;
  for (let f = 0; f < folderCount; f += 1) {
    fs.mkdirSync(path.join(libraryDir, `2026/Album_${String(f).padStart(2, '0')}`), { recursive: true });
  }
  for (let i = 0; i < photoCount; i += 1) {
    const folder = `2026/Album_${String(i % folderCount).padStart(2, '0')}`;
    const fileName = `IMG_${String(i).padStart(5, '0')}.jpg`;
    fs.writeFileSync(path.join(libraryDir, folder, fileName), buildUniqueJpeg(prefix, suffix, i));
  }
}

export async function startScaleServer(photoCount = 1200): Promise<RunningTestServer & { syncDurationMs: number }> {
  const binary = process.env.E2E_BINARY;
  if (!binary || !fs.existsSync(binary)) {
    throw new Error(`E2E_BINARY not found: ${binary ?? '<unset>'}`);
  }

  const tempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'phototracker-perf-'));
  const libraryDir = path.join(tempDir, 'library');
  const cacheDir = path.join(tempDir, 'cache');
  const dbPath = path.join(tempDir, 'photos.db');
  fs.mkdirSync(libraryDir, { recursive: true });
  fs.mkdirSync(cacheDir, { recursive: true });
  seedScaleLibrary(libraryDir, photoCount);

  const port = await getFreePort();
  const baseUrl = `http://127.0.0.1:${port}`;
  const output: string[] = [];
  const proc = spawn(binary, [], {
    cwd: tempDir,
    env: {
      ...process.env,
      LIBRARY_PATH: libraryDir,
      DB_PATH: dbPath,
      CACHE_PATH: cacheDir,
      HOST: '127.0.0.1',
      PORT: String(port),
      AUTH_DISABLED: 'true',
      COOKIE_SECURE: 'false',
      LOG_FORMAT: 'text',
      LOG_LEVEL: 'warn',
    },
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  proc.stdout.on('data', (chunk: Buffer) => output.push(chunk.toString('utf8')));
  proc.stderr.on('data', (chunk: Buffer) => output.push(chunk.toString('utf8')));

  const getLogs = () => output.join('');
  let syncDurationMs = 0;
  try {
    await waitForHealth(baseUrl, proc, getLogs);
    const syncStart = performance.now();
    await syncLibraryViaAPI(baseUrl);
    syncDurationMs = performance.now() - syncStart;
  } catch (err) {
    proc.kill('SIGKILL');
    fs.rmSync(tempDir, { recursive: true, force: true });
    throw err;
  }

  const stop = async (): Promise<void> => {
    if (proc.exitCode === null) {
      await new Promise<void>((resolve) => {
        const timer = setTimeout(() => {
          proc.kill('SIGKILL');
          resolve();
        }, 5_000);
        proc.once('exit', () => {
          clearTimeout(timer);
          resolve();
        });
        proc.kill('SIGTERM');
      });
    }
    fs.rmSync(tempDir, { recursive: true, force: true });
  };

  return { baseUrl, tempDir, libraryDir, cacheDir, dbPath, stop, syncDurationMs };
}
