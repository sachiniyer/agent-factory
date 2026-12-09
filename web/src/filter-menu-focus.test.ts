import { test } from "node:test";
import assert from "node:assert/strict";
import { replaceFilterMenuChildren, replaceProjectMenuChildren } from "./project-menu-focus.js";

// Model the browser's focus loss on removal: replaceChildren detaches the
// focused element and the browser resets document.activeElement to <body>
// (null in the stub), the exact defect the filter menu had before the fix
// (#1914). The stub mirrors project-menu-focus.test.ts so the two menus share
// the same harness shape.

class Control {
  dataset: Record<string, string> = {};
  disabled = false;
  constructor(kind: string) { this.dataset.kind = kind; }
  focus() { doc.activeElement = this; }
}
const doc = { activeElement: null as Control | null };
class Menu {
  ownerDocument = doc;
  hidden = false;
  rendered = true;
  constructor(public children: Control[]) {}
  contains(node: unknown) { return this.children.includes(node as Control); }
  replaceChildren(...children: Control[]) {
    if (this.contains(doc.activeElement)) doc.activeElement = null;
    this.children = children;
  }
  querySelectorAll() { return this.children; }
  getClientRects() { return this.rendered ? [{}] : []; }
}
function replace(menu: Menu, rows: Control[], fallback: Control) {
  replaceFilterMenuChildren(menu as unknown as HTMLElement, rows as unknown as HTMLElement[], fallback as unknown as HTMLElement);
}

for (const kind of ["working", "archived", "broken", "needs-you"]) {
  test(`filter refresh preserves focused ${kind} checkbox by identity after a rebuild`, () => {
    const old = new Control(kind);
    const menu = new Menu([old]);
    old.focus();
    const replacement = new Control(kind);
    replace(menu, [new Control("attention"), replacement, new Control("waiting-limit")], new Control("filterBtn"));
    assert.equal(doc.activeElement, replacement);
  });
}

test("a rebuild that reorders the filter items keeps focus on the same kind", () => {
  const old = new Control("archived");
  const menu = new Menu([old]);
  old.focus();
  const replacement = new Control("archived");
  replace(menu, [replacement, new Control("working"), new Control("attention")], new Control("filterBtn"));
  assert.equal(doc.activeElement, replacement);
});

test("a vanished filter item returns focus to the filter button", () => {
  for (const removed of [true, false]) {
    const old = new Control("working");
    const menu = new Menu([old]);
    old.focus();
    const fallback = new Control("filterBtn");
    const replacement = new Control("working");
    replacement.disabled = true;
    replace(menu, removed ? [] : [replacement], fallback);
    assert.equal(doc.activeElement, fallback);
  }
});

test("a filter refresh does not steal focus from another control", () => {
  const external = new Control("terminal");
  external.focus();
  replace(new Menu([new Control("working")]), [new Control("working")], new Control("filterBtn"));
  assert.equal(doc.activeElement, external);
});

test("a refresh returns focus to the filter button after the filter menu closes", () => {
  const old = new Control("working");
  const menu = new Menu([old]);
  old.focus();
  menu.hidden = true;
  menu.rendered = false;
  const fallback = new Control("filterBtn");
  replace(menu, [new Control("working")], fallback);
  assert.equal(doc.activeElement, fallback);
});

test("a refresh keeps focus in an inlined menu despite its hidden attribute", () => {
  const old = new Control("working");
  const menu = new Menu([old]);
  old.focus();
  menu.hidden = true;
  const replacement = new Control("working");
  replace(menu, [replacement], new Control("filterBtn"));
  assert.equal(doc.activeElement, replacement);
});

test("a focused keyless in-menu control falls back to the filter button, not <body>", () => {
  // Reproduces the regression: the filter menu's "Reset to default" footer
  // button carried no data-kind, so a rebuild while it held focus left the
  // helper with an undefined key. The undefined case was overloaded — it
  // returned early after replaceChildren as if focus were elsewhere, dropping
  // document.activeElement to <body> (null in the stub) with the menu still
  // open and Escape (bound on filterWrap) unreachable. A focused in-menu child
  // with no key must hand focus to the fallback instead.
  const reset = new Control("reset");
  delete reset.dataset.kind;
  const menu = new Menu([reset]);
  reset.focus();
  const fallback = new Control("filterBtn");
  replace(menu, [new Control("working")], fallback);
  assert.equal(doc.activeElement, fallback);
  assert.notEqual(doc.activeElement, null);
});

test("the filter menu's keyed Reset footer hands focus to the filter button across a rebuild", () => {
  // Mirrors the production reset button after keying: it carries
  // data-kind="reset" but sits in .af-filter-menu-foot, so the .af-filter-item
  // lookup selector does not match it. A rebuild while it holds focus must land
  // on the filter button fallback rather than <body>. Unlike the shared stub
  // above, this harness's querySelectorAll honors the selector — the only
  // faithful model of which controls the helper actually considers as
  // replacement candidates.
  class Btn {
    dataset: Record<string, string> = {};
    disabled = false;
    classList = new Set<string>();
    constructor(kind: string, cls: string) {
      this.dataset.kind = kind;
      if (cls) for (const c of cls.split(/\s+/)) this.classList.add(c);
    }
    focus() { rdoc.activeElement = this; }
  }
  const rdoc = { activeElement: null as Btn | null };
  class FMenu {
    ownerDocument = rdoc;
    hidden = false;
    rendered = true;
    children: Btn[] = [];
    constructor(c: Btn[]) { this.children = c; }
    contains(n: unknown) { return this.children.includes(n as Btn); }
    replaceChildren(...c: Btn[]) {
      if (this.contains(rdoc.activeElement)) rdoc.activeElement = null;
      this.children = c;
    }
    querySelectorAll(selector: string): Btn[] {
      const classes = selector.split(",").map(s => s.trim().replace(/^\./, ""));
      return this.children.filter(b => classes.some(c => b.classList.has(c)));
    }
    getClientRects() { return this.rendered ? [{}] : []; }
  }
  const reset = new Btn("reset", "af-ghost af-filter-reset");
  const menu = new FMenu([reset]);
  reset.focus();
  const fallback = new Btn("filterBtn", "af-rail-filter");
  replaceFilterMenuChildren(
    menu as unknown as HTMLElement,
    [new Btn("working", "af-filter-item"), new Btn("reset", "af-ghost af-filter-reset")] as unknown as HTMLElement[],
    fallback as unknown as HTMLElement,
  );
  assert.equal(rdoc.activeElement, fallback);
  assert.notEqual(rdoc.activeElement, null);
});

test("contrast: the project menu's rebuild also restores focus (same harness)", () => {
  // Isolates the defect to the filter menu: the same harness run through the
  // real replaceProjectMenuChildren restores focus, proving the stub models
  // focus loss/restore correctly and only the filter menu was missing it.
  class ProjectControl {
    dataset: Record<string, string> = {};
    disabled = false;
    constructor(key: string) { this.dataset.projectFocus = key; }
    focus() { pdoc.activeElement = this; }
  }
  const pdoc = { activeElement: null as ProjectControl | null };
  class ProjectMenu {
    ownerDocument = pdoc;
    hidden = false;
    rendered = true;
    constructor(public children: ProjectControl[]) {}
    contains(node: unknown) { return this.children.includes(node as ProjectControl); }
    replaceChildren(...children: ProjectControl[]) {
      if (this.contains(pdoc.activeElement)) pdoc.activeElement = null;
      this.children = children;
    }
    querySelectorAll() { return this.children; }
    getClientRects() { return this.rendered ? [{}] : []; }
  }
  const old = new ProjectControl("project:/work/todo-cli");
  const menu = new ProjectMenu([old]);
  old.focus();
  const replacement = new ProjectControl("project:/work/todo-cli");
  replaceProjectMenuChildren(
    menu as unknown as HTMLElement,
    [replacement] as unknown as HTMLElement[],
    new ProjectControl("trigger") as unknown as HTMLElement,
  );
  assert.equal(pdoc.activeElement, replacement);
});
