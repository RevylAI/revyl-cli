'use strict';

const crypto = require('crypto');
const fs = require('fs');
const path = require('path');

const PLATFORMS = [
  { os: 'darwin', cpu: 'arm64', asset: 'revyl-darwin-arm64' },
  { os: 'darwin', cpu: 'x64', asset: 'revyl-darwin-amd64' },
  { os: 'linux', cpu: 'arm64', asset: 'revyl-linux-arm64' },
  { os: 'linux', cpu: 'x64', asset: 'revyl-linux-amd64' },
  { os: 'win32', cpu: 'arm64', asset: 'revyl-windows-arm64.exe' },
  { os: 'win32', cpu: 'x64', asset: 'revyl-windows-amd64.exe' },
];

const WRAPPERS = ['revyl', 'mcp'];

const npmDir = path.join(__dirname, '..');
const cliDir = path.join(npmDir, '..');

function readChecksums(releaseDir) {
  const checksums = new Map();
  for (const line of fs.readFileSync(path.join(releaseDir, 'checksums.txt'), 'utf8').split('\n')) {
    const match = /^([0-9a-f]{64}) [ *]?(\S+)$/.exec(line.trim());
    if (match) checksums.set(match[2], match[1]);
  }
  return checksums;
}

function writeManifest(directory, manifest) {
  fs.writeFileSync(path.join(directory, 'package.json'), `${JSON.stringify(manifest, null, 2)}\n`);
}

function stagePackages(releaseDir, outDir) {
  const mainManifest = JSON.parse(fs.readFileSync(path.join(npmDir, 'package.json'), 'utf8'));
  const { version } = mainManifest;
  const cliVersion = fs.readFileSync(path.join(cliDir, 'VERSION'), 'utf8').trim();
  if (version !== cliVersion) {
    throw new Error(`npm/package.json version ${version} does not match VERSION ${cliVersion}`);
  }

  const checksums = readChecksums(releaseDir);
  fs.mkdirSync(outDir);
  const optionalDependencies = {};

  for (const platform of PLATFORMS) {
    const binary = fs.readFileSync(path.join(releaseDir, platform.asset));
    const digest = crypto.createHash('sha256').update(binary).digest('hex');
    if (checksums.get(platform.asset) !== digest) {
      throw new Error(`${platform.asset} has sha256 ${digest}, which does not match checksums.txt`);
    }

    const name = `@revyl/cli-${platform.os}-${platform.cpu}`;
    const packageDir = path.join(outDir, `cli-${platform.os}-${platform.cpu}`);
    fs.mkdirSync(path.join(packageDir, 'bin'), { recursive: true });
    fs.writeFileSync(path.join(packageDir, 'bin', platform.os === 'win32' ? 'revyl.exe' : 'revyl'), binary, { mode: 0o755 });
    fs.copyFileSync(path.join(cliDir, 'LICENSE'), path.join(packageDir, 'LICENSE'));
    writeManifest(packageDir, {
      name,
      version,
      description: `The ${platform.os}-${platform.cpu} binary for @revyl/cli.`,
      homepage: mainManifest.homepage,
      repository: { ...mainManifest.repository, directory: undefined },
      license: mainManifest.license,
      author: mainManifest.author,
      os: [platform.os],
      cpu: [platform.cpu],
      files: ['bin'],
      preferUnplugged: true,
      publishConfig: mainManifest.publishConfig,
    });
    optionalDependencies[name] = version;
  }

  const mainDir = path.join(outDir, 'cli');
  fs.mkdirSync(path.join(mainDir, 'bin'), { recursive: true });
  fs.copyFileSync(path.join(npmDir, 'bin', 'revyl.js'), path.join(mainDir, 'bin', 'revyl.js'));
  fs.chmodSync(path.join(mainDir, 'bin', 'revyl.js'), 0o755);
  fs.copyFileSync(path.join(npmDir, 'README.md'), path.join(mainDir, 'README.md'));
  fs.copyFileSync(path.join(cliDir, 'LICENSE'), path.join(mainDir, 'LICENSE'));
  writeManifest(mainDir, { ...mainManifest, optionalDependencies });

  for (const wrapper of WRAPPERS) {
    const sourceDir = path.join(npmDir, wrapper);
    const wrapperDir = path.join(outDir, wrapper);
    fs.cpSync(sourceDir, wrapperDir, { recursive: true });
    fs.copyFileSync(path.join(cliDir, 'LICENSE'), path.join(wrapperDir, 'LICENSE'));
    const wrapperManifest = JSON.parse(fs.readFileSync(path.join(sourceDir, 'package.json'), 'utf8'));
    writeManifest(wrapperDir, {
      name: wrapperManifest.name,
      version,
      ...wrapperManifest,
      homepage: mainManifest.homepage,
      repository: { ...mainManifest.repository, directory: `npm/${wrapper}` },
      license: mainManifest.license,
      author: mainManifest.author,
      dependencies: { [mainManifest.name]: version },
      engines: mainManifest.engines,
      publishConfig: mainManifest.publishConfig,
    });
  }
}

module.exports = { PLATFORMS, WRAPPERS, stagePackages };

if (require.main === module) {
  const [releaseDir, outDir] = process.argv.slice(2);
  if (!releaseDir || !outDir) {
    console.error('usage: node npm/scripts/stage.js <release-dir> <out-dir>');
    process.exit(2);
  }
  stagePackages(releaseDir, outDir);
}
