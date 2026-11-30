'use strict';

const assert = require('node:assert/strict');
const { spawn, spawnSync } = require('node:child_process');
const crypto = require('node:crypto');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');

const { PLATFORMS, stagePackages } = require('../scripts/stage.js');

const npmDir = path.join(__dirname, '..');
const version = require('../package.json').version;

function temporaryDirectory(t) {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'revyl-npm-'));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  return directory;
}

function writeRelease(directory, corruptAsset) {
  const lines = PLATFORMS.map(({ asset }) => {
    fs.writeFileSync(path.join(directory, asset), `binary ${asset}`);
    const digest = crypto.createHash('sha256').update(asset === corruptAsset ? 'other' : `binary ${asset}`).digest('hex');
    return `${digest}  ${asset}`;
  });
  fs.writeFileSync(path.join(directory, 'checksums.txt'), `${lines.join('\n')}\n`);
}

test('stagePackages pins every platform package to the CLI version', (t) => {
  const root = temporaryDirectory(t);
  writeRelease(root);

  stagePackages(root, path.join(root, 'out'));

  const main = JSON.parse(fs.readFileSync(path.join(root, 'out', 'cli', 'package.json'), 'utf8'));
  assert.equal(main.name, '@revyl/cli');
  assert.equal(main.version, fs.readFileSync(path.join(npmDir, '..', 'VERSION'), 'utf8').trim());
  assert.deepEqual(
    main.optionalDependencies,
    Object.fromEntries(PLATFORMS.map(({ os: platformOs, cpu }) => [`@revyl/cli-${platformOs}-${cpu}`, version])),
  );
  for (const { os: platformOs, cpu, asset } of PLATFORMS) {
    const packageDir = path.join(root, 'out', `cli-${platformOs}-${cpu}`);
    const manifest = JSON.parse(fs.readFileSync(path.join(packageDir, 'package.json'), 'utf8'));
    assert.equal(manifest.name, `@revyl/cli-${platformOs}-${cpu}`);
    assert.equal(manifest.version, version);
    assert.deepEqual([manifest.os, manifest.cpu], [[platformOs], [cpu]]);
    const binary = path.join(packageDir, 'bin', platformOs === 'win32' ? 'revyl.exe' : 'revyl');
    assert.equal(fs.readFileSync(binary, 'utf8'), `binary ${asset}`);
  }
});

test('stagePackages refuses a binary whose checksum does not match', (t) => {
  const root = temporaryDirectory(t);
  writeRelease(root, 'revyl-linux-amd64');

  assert.throws(() => stagePackages(root, path.join(root, 'out')), /revyl-linux-amd64 has sha256 .* does not match/);
});

function installLauncher(t, binaryScript) {
  const root = temporaryDirectory(t);
  const launcher = path.join(root, 'node_modules', '@revyl', 'cli', 'bin', 'revyl.js');
  fs.mkdirSync(path.dirname(launcher), { recursive: true });
  fs.copyFileSync(path.join(npmDir, 'bin', 'revyl.js'), launcher);
  if (binaryScript) {
    const platformDir = path.join(root, 'node_modules', '@revyl', `cli-${process.platform}-${process.arch}`);
    fs.mkdirSync(path.join(platformDir, 'bin'), { recursive: true });
    fs.writeFileSync(path.join(platformDir, 'package.json'), '{"name":"platform"}');
    fs.writeFileSync(path.join(platformDir, 'bin', 'revyl'), binaryScript, { mode: 0o755 });
  }
  return launcher;
}

const posixOnly = { skip: process.platform === 'win32' && 'fake binaries are shell scripts' };

function launcherModes(t) {
  const withoutExecve = path.join(temporaryDirectory(t), 'without-execve.js');
  fs.writeFileSync(withoutExecve, 'delete process.execve;\n');
  return [
    ['exec', []],
    ['spawn', ['--require', withoutExecve]],
  ];
}

test('launcher passes arguments and exit status through', posixOnly, (t) => {
  const launcher = installLauncher(t, '#!/bin/sh\necho "$@"\nexit 7\n');

  for (const [mode, nodeArgs] of launcherModes(t)) {
    const result = spawnSync(process.execPath, [...nodeArgs, launcher, 'device', '--json'], { encoding: 'utf8' });

    assert.equal(result.stdout, 'device --json\n', mode);
    assert.equal(result.status, 7, mode);
  }
});

test('launcher reports a binary it cannot execute', posixOnly, (t) => {
  const launcher = installLauncher(t, '#!/bin/sh\nexit 0\n');
  fs.chmodSync(path.join(path.dirname(launcher), '..', '..', `cli-${process.platform}-${process.arch}`, 'bin', 'revyl'), 0o644);

  const result = spawnSync(process.execPath, [launcher, 'version'], { encoding: 'utf8' });

  assert.equal(result.status, 1);
  assert.match(result.stderr, /revyl: could not start .*EACCES/);
});

test('launcher names the missing platform package', (t) => {
  const launcher = installLauncher(t);

  const result = spawnSync(process.execPath, [launcher, 'version'], { encoding: 'utf8' });

  assert.equal(result.status, 1);
  assert.match(result.stderr, new RegExp(`@revyl/cli-${process.platform}-${process.arch} is not installed`));
});

function runUntilReady(nodeArgs, launcher, options = {}) {
  const child = spawn(process.execPath, [...nodeArgs, launcher], { stdio: ['ignore', 'pipe', 'inherit'], ...options });
  let stdout = '';
  const ready = new Promise((resolve) => {
    child.stdout.on('data', (chunk) => {
      stdout += chunk;
      if (stdout.includes('ready')) resolve();
    });
  });
  const exited = new Promise((resolve) => child.on('exit', (code) => resolve({ code, stdout })));
  return { child, ready, exited };
}

const cleanupBinary = (signal, status) =>
  `#!/bin/sh\ntrap 'echo cleaned; exit ${status}' ${signal}\necho ready\nwhile :; do sleep 0.1; done\n`;

for (const [signal, trapName, status] of [
  ['SIGINT', 'INT', 130],
  ['SIGTERM', 'TERM', 3],
]) {
  test(`launcher delivers ${signal} to the binary and waits for it to clean up`, posixOnly, async (t) => {
    const launcher = installLauncher(t, cleanupBinary(trapName, status));
    for (const [mode, nodeArgs] of launcherModes(t)) {
      const { child, ready, exited } = runUntilReady(nodeArgs, launcher);
      await ready;

      child.kill(signal);

      assert.deepEqual(await exited, { code: status, stdout: 'ready\ncleaned\n' }, mode);
    }
  });
}

test('a process-group interrupt reaches the binary once', posixOnly, async (t) => {
  const launcher = installLauncher(
    t,
    "#!/bin/sh\nn=0\ntrap 'n=$((n+1))' INT\necho ready\nwhile [ \"$n\" -eq 0 ]; do sleep 0.05; done\nsleep 0.3\necho \"interrupts=$n\"\n",
  );
  const { child, ready, exited } = runUntilReady([], launcher, { detached: true });
  await ready;

  process.kill(-child.pid, 'SIGINT');

  assert.deepEqual(await exited, { code: 0, stdout: 'ready\ninterrupts=1\n' });
});
