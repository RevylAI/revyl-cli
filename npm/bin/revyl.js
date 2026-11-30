#!/usr/bin/env node
'use strict';

const { spawn } = require('child_process');
const fs = require('fs');
const path = require('path');

const platformPackage = `@revyl/cli-${process.platform}-${process.arch}`;
const binaryName = process.platform === 'win32' ? 'revyl.exe' : 'revyl';

let binaryPath;
try {
  binaryPath = path.join(path.dirname(require.resolve(`${platformPackage}/package.json`)), 'bin', binaryName);
} catch {
  console.error(`revyl: ${platformPackage} is not installed, so there is no Revyl binary for ${process.platform}-${process.arch}.`);
  console.error('Reinstall @revyl/cli without --omit=optional or --no-optional, or install the CLI with:');
  console.error('  curl -fsSL https://revyl.com/install.sh | sh');
  process.exit(1);
}

const args = process.argv.slice(2);

function canExecInPlace() {
  if (process.platform === 'win32' || typeof process.execve !== 'function') return false;
  try {
    fs.accessSync(binaryPath, fs.constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

// A failed process.execve aborts Node, so exec only a binary the OS will run.
if (canExecInPlace()) {
  process.execve(binaryPath, [binaryPath, ...args], process.env);
}

const onTerminal = process.stdin.isTTY || process.stdout.isTTY || process.stderr.isTTY;

// A terminal's Ctrl-C already reaches the binary through the process group.
process.on('SIGINT', () => {
  if (!onTerminal) child.kill('SIGINT');
});
process.on('SIGTERM', () => child.kill('SIGTERM'));

const child = spawn(binaryPath, args, { stdio: 'inherit' });

child.on('error', (error) => {
  console.error(`revyl: could not start ${binaryPath}: ${error.message}`);
  process.exit(1);
});

child.on('exit', (code, signal) => {
  if (signal) {
    process.removeAllListeners(signal);
    process.kill(process.pid, signal);
    return;
  }
  process.exit(code);
});
