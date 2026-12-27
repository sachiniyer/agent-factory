// The phone drawer's project name (#8900) opens the SAME project menu as the
// app bar's switcher: opened from the drawer it moves under the drawer's
// heading, and closing it always puts it back in the switcher.

import { test } from "node:test";
import assert from "node:assert/strict";

import { installFakeDom, type FakeElement } from "./fakedom.js";
import { AppShell } from "./ui.js";

function harness() {
  const el = (tag = "div") => document.createElement(tag) as unknown as FakeElement & HTMLElement;
  const self = {
    projectMenuOpen: false,
    projectMenu: el(),
    projectSwitchWrap: el(),
    projectSwitchBtn: el("button"),
    railProjectBtn: el("button"),
    railProjectSlot: el(),
    closeFilterMenu: () => {},
    phone: { matches: true },
  };
  self.projectSwitchWrap.append(self.projectSwitchBtn, self.projectMenu);
  self.projectMenu.hidden = true;
  const proto = AppShell.prototype as unknown as Record<string, (this: unknown, ...a: unknown[]) => void>;
  const open = (inRail?: boolean) => proto.openProjectMenu!.call(self, inRail);
  const close = () => proto.closeProjectMenu!.call(self);
  Object.assign(self, { closeProjectMenu: close });
  return { self, open, close };
}

test("opened from the drawer, the one menu moves under its heading and comes home on close", () => {
  const dom = installFakeDom();
  try {
    const { self, open, close } = harness();
    open(true);
    assert.equal(self.projectMenu.parentNode, self.railProjectSlot);
    assert.equal(self.projectMenu.hidden, false);
    assert.equal(self.railProjectBtn.getAttribute("aria-expanded"), "true");
    assert.notEqual(self.projectSwitchBtn.getAttribute("aria-expanded"), "true");
    close();
    assert.equal(self.projectMenu.parentNode, self.projectSwitchWrap, "home again");
    assert.equal(self.projectMenu.hidden, true);
    assert.equal(self.railProjectBtn.getAttribute("aria-expanded"), "false");
  } finally { dom.restore(); }
});

test("opening from the app bar while the drawer holds it brings it back first", () => {
  const dom = installFakeDom();
  try {
    const { self, open } = harness();
    open(true);
    open(false);
    assert.equal(self.projectMenu.parentNode, self.projectSwitchWrap);
    assert.equal(self.projectSwitchBtn.getAttribute("aria-expanded"), "true");
    assert.equal(self.railProjectBtn.getAttribute("aria-expanded"), "false");
  } finally { dom.restore(); }
});

test("leaving the phone layout closes a list the drawer opened, and leaves the app bar's alone", () => {
  const dom = installFakeDom();
  try {
    const { self, open } = harness();
    const offPhone = () => (AppShell.prototype as unknown as Record<string, (this: unknown) => void>).closeRailProjectMenuOffPhone!.call(self);
    open(true);
    offPhone(); // still a phone: nothing happens
    assert.equal(self.projectMenu.parentNode, self.railProjectSlot);
    self.phone.matches = false;
    offPhone();
    assert.equal(self.projectMenu.parentNode, self.projectSwitchWrap, "home again");
    assert.equal(self.projectMenu.hidden, true);
    open(false);
    offPhone();
    assert.equal(self.projectMenu.hidden, false, "the app bar's list stays open");
  } finally { dom.restore(); }
});
