// #8906: narrowing the status filter must reveal its matches, so a fold held
// against the selection is dropped when the filter changes. The functions run
// from index.ts itself, against a fake store.

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";

function topLevelFunction(source: string, name: string): string {
  const ast = ts.createSourceFile("index.ts", source, ts.ScriptTarget.Latest, true);
  const node = ast.statements.find((s) => ts.isFunctionDeclaration(s) && s.name?.text === name);
  assert.ok(node, `index.ts must declare ${name}`);
  return node.getText(ast);
}

test("a filter change drops the held fold, so its matches show", () => {
  const source = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  const sets: Record<string, unknown>[] = [];
  const context = {
    store: { set: (patch: Record<string, unknown>) => sets.push(patch) },
    withKind: (f: object, kind: string, on: boolean) => ({ ...f, [kind]: on }),
    defaultFilter: () => ({ archived: false }),
    persistFilter: () => {},
  };
  const code = ts.transpileModule(`let durableFilter = {};\n${topLevelFunction(source, "setStatusFilter")}\n${topLevelFunction(source, "resetStatusFilter")}`,
    { compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None } }).outputText;
  runInNewContext(code, context);
  const app = context as typeof context & { setStatusFilter(kind: string, on: boolean): void; resetStatusFilter(): void };
  app.setStatusFilter("working", false);
  app.resetStatusFilter();
  assert.equal(sets.length, 2);
  for (const patch of sets) {
    assert.ok("treeFolded" in patch && patch.treeFolded === undefined, "the held fold is dropped");
    assert.ok("statusFilter" in patch);
  }
});
