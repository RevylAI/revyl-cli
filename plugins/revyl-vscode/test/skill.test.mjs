import assert from 'node:assert/strict';
import { existsSync, readFileSync } from 'node:fs';
import path from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const packageRoot = fileURLToPath(new URL('..', import.meta.url));
const manifest = JSON.parse(readFileSync(path.join(packageRoot, 'package.json'), 'utf8'));

test('each contributed skill exists and is named after its folder', () => {
  for (const { path: skillPath } of manifest.contributes.chatSkills) {
    const file = path.join(packageRoot, skillPath);
    assert.ok(existsSync(file), `${skillPath} is missing`);
    const name = readFileSync(file, 'utf8').match(/^---\nname: (.+)\n/)?.[1];
    assert.equal(name, path.basename(path.dirname(file)));
  }
});
