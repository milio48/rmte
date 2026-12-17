"use strict";

const crypto = require("node:crypto");
const fs = require("node:fs");
const http = require("node:http");
const https = require("node:https");
const path = require("node:path");
const { Transform } = require("node:stream");
const { pipeline } = require("node:stream/promises");

const RELEASE_BASE_PREFIX = "https://github.com/milio48/rmte/releases/download";
const REQUEST_TIMEOUT_MS = 60_000;
const MAX_REDIRECTS = 5;
const MAX_CHECKSUMS_BYTES = 1024 * 1024; // 1 MB

const PLATFORM_MAP = {
  linux: "linux",
  darwin: "darwin",
  win32: "windows",
};

const ARCH_MAP = {
  x64: "amd64",
  arm64: "arm64",
};

function resolveAsset(platform = process.platform, arch = process.arch) {
  const goos = PLATFORM_MAP[platform];
  if (!goos) {
    throw new Error(
      `Unsupported OS platform "${platform}". Supported platforms: ${Object.keys(PLATFORM_MAP).join(", ")}.`
    );
  }
  const goarch = ARCH_MAP[arch];
  if (!goarch) {
    throw new Error(
      `Unsupported CPU architecture "${arch}". Supported architectures: ${Object.keys(ARCH_MAP).join(", ")}.`
    );
  }
  const ext = platform === "win32" ? ".exe" : "";
  return {
    goos,
    goarch,
    assetName: `rmte-${goos}-${goarch}${ext}`,
    binaryName: `rmte${ext}`,
  };
}

function parseChecksums(text) {
  const map = new Map();
  const lines = String(text).split(/\r?\n/);
  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (!line) continue;
    const match = line.match(/^([0-9a-fA-F]{64})\s+[*]?(.+)$/);
    if (!match) continue;
    const hash = match[1].toLowerCase();
    let filename = match[2].trim();
    if (filename.startsWith("./")) {
      filename = filename.slice(2);
    }
    filename = path.posix.basename(filename);
    if (filename) {
      map.set(filename, hash);
    }
  }
  return map;
}

function requestStream(targetUrl, { version = "0.0.0", redirectsLeft = MAX_REDIRECTS } = {}) {
  return new Promise((resolve, reject) => {
    let parsed;
    try {
      parsed = new URL(targetUrl);
    } catch (err) {
      reject(new Error(`Invalid URL "${targetUrl}": ${err.message}`));
      return;
    }

    if (parsed.protocol !== "https:" && parsed.protocol !== "http:") {
      reject(new Error(`Unsupported URL protocol "${parsed.protocol}"`));
      return;
    }

    const client = parsed.protocol === "https:" ? https : http;
    const req = client.get(
      parsed,
      {
        headers: {
          "User-Agent": `rmte-npm-installer/${version}`,
          Accept: "application/octet-stream, text/plain, */*",
        },
      },
      (res) => {
        const status = res.statusCode || 0;
        if (status >= 300 && status < 400 && res.headers.location) {
          res.resume();
          if (redirectsLeft <= 0) {
            reject(new Error(`Too many redirects fetching ${targetUrl}`));
            return;
          }
          let nextUrl;
          try {
            nextUrl = new URL(res.headers.location, parsed);
          } catch (err) {
            reject(new Error(`Invalid redirect location "${res.headers.location}": ${err.message}`));
            return;
          }
          if (parsed.protocol === "https:" && nextUrl.protocol !== "https:") {
            reject(new Error(`Refused insecure HTTPS->${nextUrl.protocol} redirect to ${nextUrl.toString()}`));
            return;
          }
          resolve(
            requestStream(nextUrl.toString(), {
              version,
              redirectsLeft: redirectsLeft - 1,
            })
          );
          return;
        }

        if (status !== 200) {
          res.resume();
          reject(new Error(`HTTP ${status} while downloading ${targetUrl}`));
          return;
        }

        resolve(res);
      }
    );

    req.setTimeout(REQUEST_TIMEOUT_MS, () => {
      req.destroy(new Error(`Request timed out after ${REQUEST_TIMEOUT_MS}ms for ${targetUrl}`));
    });

    req.on("error", reject);
  });
}

async function fetchText(targetUrl, opts) {
  const res = await requestStream(targetUrl, opts);
  const chunks = [];
  let total = 0;
  for await (const chunk of res) {
    total += chunk.length;
    if (total > MAX_CHECKSUMS_BYTES) {
      res.destroy();
      throw new Error(`checksums.txt exceeded ${MAX_CHECKSUMS_BYTES} bytes limit`);
    }
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString("utf8");
}

async function downloadAndVerifyBinary(targetUrl, destPath, expectedHash, platform, opts) {
  if (!/^[0-9a-f]{64}$/.test(expectedHash)) {
    throw new Error(`Invalid expected SHA-256 digest format: ${expectedHash}`);
  }

  const dir = path.dirname(destPath);
  fs.mkdirSync(dir, { recursive: true });
  const tmpPath = path.join(dir, `.${path.basename(destPath)}.tmp-${process.pid}-${Date.now()}`);

  try {
    const res = await requestStream(targetUrl, opts);
    const hash = crypto.createHash("sha256");
    let bytes = 0;
    const hasher = new Transform({
      transform(chunk, _encoding, callback) {
        bytes += chunk.length;
        hash.update(chunk);
        callback(null, chunk);
      },
    });

    await pipeline(res, hasher, fs.createWriteStream(tmpPath, { mode: 0o755 }));

    if (bytes === 0) {
      throw new Error(`Downloaded empty binary from ${targetUrl}`);
    }

    const actualHash = hash.digest("hex");
    const expectedBuf = Buffer.from(expectedHash, "hex");
    const actualBuf = Buffer.from(actualHash, "hex");
    if (actualBuf.length !== expectedBuf.length || !crypto.timingSafeEqual(actualBuf, expectedBuf)) {
      throw new Error(
        `SHA-256 checksum mismatch for ${path.basename(destPath)}! Expected ${expectedHash}, got ${actualHash}. Installation aborted.`
      );
    }

    fs.renameSync(tmpPath, destPath);
    if (platform !== "win32") {
      fs.chmodSync(destPath, 0o755);
    }
  } catch (err) {
    fs.rmSync(tmpPath, { force: true });
    throw err;
  }
}

async function installBinary({
  version,
  platform = process.platform,
  arch = process.arch,
  destDir = __dirname,
  baseUrl,
} = {}) {
  if (!version || typeof version !== "string" || /\s/.test(version)) {
    throw new Error(`Invalid package version "${version}"`);
  }
  const cleanVersion = version.replace(/^v/, "");
  const effectiveBase = (baseUrl || `${RELEASE_BASE_PREFIX}/v${cleanVersion}`).replace(/\/+$/, "");
  const { assetName, binaryName } = resolveAsset(platform, arch);

  const checksumsUrl = `${effectiveBase}/checksums.txt`;
  const checksumsText = await fetchText(checksumsUrl, { version: cleanVersion });
  const checksums = parseChecksums(checksumsText);
  const expectedHash = checksums.get(assetName);
  if (!expectedHash) {
    throw new Error(`Asset "${assetName}" not listed in ${checksumsUrl}. Installation aborted.`);
  }

  const binaryUrl = `${effectiveBase}/${assetName}`;
  const destPath = path.join(destDir, "vendor", binaryName);
  await downloadAndVerifyBinary(binaryUrl, destPath, expectedHash, platform, {
    version: cleanVersion,
  });

  return { assetName, destPath, sha256: expectedHash };
}

async function main() {
  const pkgPath = path.join(__dirname, "package.json");
  const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8"));
  const result = await installBinary({ version: pkg.version });
  process.stderr.write(`rmte: installed ${result.assetName} (SHA-256 verified: ${result.sha256})\n`);
}

if (require.main === module) {
  main().catch((err) => {
    console.error(`rmte install error: ${err.message}`);
    process.exit(1);
  });
}

module.exports = {
  RELEASE_BASE_PREFIX,
  resolveAsset,
  parseChecksums,
  downloadAndVerifyBinary,
  installBinary,
};
