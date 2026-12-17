#!/usr/bin/env node
"use strict";

const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { spawn } = require("node:child_process");

function getBinaryPath() {
  const exeName = process.platform === "win32" ? "rmte.exe" : "rmte";
  return path.join(__dirname, "..", "vendor", exeName);
}

function main() {
  const binPath = getBinaryPath();
  if (!fs.existsSync(binPath)) {
    console.error(
      `rmte: binary not found at ${binPath}. Reinstall without --ignore-scripts or run "node ${path.resolve(__dirname, "..", "install.js")}".`
    );
    process.exit(1);
  }

  // Inherit stdio directly so `rmte mcp` stdio JSON-RPC never receives wrapper output on stdout.
  const child = spawn(binPath, process.argv.slice(2), {
    stdio: "inherit",
    windowsHide: false,
  });

  const isWindows = process.platform === "win32";
  const signals = isWindows ? ["SIGINT", "SIGTERM"] : ["SIGINT", "SIGTERM", "SIGHUP"];
  const handlers = new Map();

  for (const sig of signals) {
    const handler = () => {
      // On Windows, Ctrl+C / CTRL_BREAK is delivered by the console to the child directly;
      // calling child.kill(sig) on win32 calls TerminateProcess and skips cleanup.
      if (!isWindows && child.exitCode === null && child.signalCode === null) {
        try {
          child.kill(sig);
        } catch {
          // Ignore if child already exited.
        }
      }
    };
    handlers.set(sig, handler);
    process.on(sig, handler);
  }

  const cleanupListeners = () => {
    for (const [sig, handler] of handlers.entries()) {
      process.removeListener(sig, handler);
    }
  };

  child.on("error", (err) => {
    cleanupListeners();
    console.error(`rmte: failed to launch ${binPath}: ${err.message}`);
    process.exit(1);
  });

  child.on("exit", (code, signal) => {
    cleanupListeners();
    if (signal) {
      if (!isWindows) {
        try {
          process.kill(process.pid, signal);
          return;
        } catch {
          // Fall through to POSIX signal exit code convention.
        }
      }
      const sigNum = (os.constants && os.constants.signals && os.constants.signals[signal]) || 15;
      process.exit(128 + sigNum);
      return;
    }
    process.exit(typeof code === "number" ? code : 1);
  });
}

if (require.main === module) {
  main();
}

module.exports = { getBinaryPath };
