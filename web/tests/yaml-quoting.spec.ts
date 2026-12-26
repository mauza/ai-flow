import { test, expect } from "@playwright/test";
import { parse } from "yaml";
import { addNode, nodeTemplate, renameNode, setNodeField, setTransition } from "../src/flow/yamlEdit";

// The server reads YAML 1.1, where a bare yes or no is a boolean.
const nodes = (y: string) => parse(y, { version: "1.1" }).spec.nodes;
const empty = "spec:\n  nodes: {}\n";

test("YAML edits quote names that YAML 1.1 reads as booleans", () => {
  let y = addNode(empty, "decide", nodeTemplate("llm", ["m"]));
  y = setTransition(y, "decide", "yes", "$success");
  y = setTransition(y, "decide", "no", "$fail");
  expect(nodes(y).decide.outcomes).toEqual(["yes", "no"]);
  expect(Object.keys(nodes(y).decide.next)).toEqual(["yes", "no"]);
  expect(y).toContain('"yes": $success');
  y = setNodeField(y, "decide", ["outcomes"], ["on", "off"]);
  expect(nodes(y).decide.outcomes).toEqual(["on", "off"]);
});

test("any edit repairs bare names already in the text", () => {
  const y = renameNode("spec:\n  start: a\n  nodes:\n    a: { outcomes: [yes], next: { yes: $success }, fail_fast: true }\n", "a", "b");
  expect(nodes(y).b).toEqual({ outcomes: ["yes"], next: { yes: "$success" }, fail_fast: true });
});
