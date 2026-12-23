// Test helper: escapes every RegExp metacharacter, backslash included, so a
// literal string can be embedded in a pattern verbatim.
export function escapeRegExp(text: string): string {
  return text.replace(/[\\^$.*+?()[\]{}|/-]/g, "\\$&");
}
