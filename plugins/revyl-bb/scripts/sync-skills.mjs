#!/usr/bin/env node
// Copies the CLI dev-loop skill this plugin bundles from revyl-cli/skills/.
// With --check, fails instead of writing when the copy is stale.
import { cpSync, existsSync, readdirSync, readFileSync, rmSync, statSync } from "node:fs"
import { join, relative } from "node:path"
import { fileURLToPath } from "node:url"

const pluginRoot = fileURLToPath(new URL("..", import.meta.url))
const source = join(pluginRoot, "..", "..", "skills", "revyl-cli-dev-loop")
const target = join(pluginRoot, "skills", "revyl-cli-dev-loop")

function listFiles(directory) {
  if (!existsSync(directory)) return []
  return readdirSync(directory, { recursive: true })
    .map((entry) => join(directory, entry))
    .filter((path) => statSync(path).isFile())
    .map((path) => relative(directory, path))
    .sort()
}

export function devLoopSkillIsStale() {
  const files = listFiles(source)
  return (
    JSON.stringify(files) !== JSON.stringify(listFiles(target)) ||
    files.some((file) => !readFileSync(join(source, file)).equals(readFileSync(join(target, file))))
  )
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  if (process.argv.includes("--check")) {
    if (devLoopSkillIsStale()) {
      console.error("skills/revyl-cli-dev-loop is stale; run node scripts/sync-skills.mjs")
      process.exit(1)
    }
  } else {
    rmSync(target, { recursive: true, force: true })
    cpSync(source, target, { recursive: true })
  }
}
