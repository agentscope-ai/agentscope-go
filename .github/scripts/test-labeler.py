"""Run with python3 .github/scripts/test-labeler.py (requires PyYAML and Node)."""
import json
import subprocess
from pathlib import Path

import yaml

workflow = yaml.safe_load((Path(__file__).parents[1] / "workflows/labeler.yml").read_text())
events = workflow[True]  # PyYAML interprets the YAML 1.1 key "on" as true.
assert "pull_request_target" not in events
assert events["schedule"][0]["cron"]
assert events["issues"]["types"] == ["opened", "edited"]
jobs = workflow["jobs"]
assert jobs["issue-labels"]["if"] == "github.event_name == 'issues'"
job = jobs["pr-labels"]
assert job["if"] == "github.event_name == 'schedule'"
listing, labeler = job["steps"]
assert labeler["if"] == "steps.open.outputs.numbers != ''"
assert labeler["with"]["pr-number"] == "${{ steps.open.outputs.numbers }}"

# Execute the actual workflow script against a paginated API fixture.
fixture = r"""
const assert = require('node:assert/strict');
const context = {repo: {owner: 'org', repo: 'project'}};
const list = () => {};
let pages;
const github = {rest: {pulls: {list}}, async paginate(method, options) {
  assert.equal(method, list);
  assert.deepEqual(options, {...context.repo, state: 'open', per_page: 100});
  return pages.flat();
}};
const run = new (Object.getPrototypeOf(async function(){}).constructor)(
  'github', 'context', 'core', SCRIPT);
(async () => {
  const first = Array.from({length: 100}, (_, i) => ({number: i + 1}));
  for (const pagesFixture of [[], [first, [{number: 301}]]]) {
    pages = pagesFixture;
    const output = {};
    await run(github, context, {setOutput: (key, value) => output[key] = value});
    assert.equal(output.numbers, pages.flat().map(pr => pr.number).join('\n'));
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
"""
subprocess.run(["node", "-e", fixture.replace("SCRIPT", json.dumps(listing["with"]["script"]))], check=True)
