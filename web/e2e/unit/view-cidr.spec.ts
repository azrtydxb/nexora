import { test, expect } from "@playwright/test";
import {
  parseViewCidrs,
  validateViewCidrs,
  validateViewName,
  viewCidrProblem,
} from "../../src/lib/viewCidr";

test("valid IPv4 and IPv6 prefixes pass", () => {
  for (const c of [
    "10.0.0.0/8",
    "192.168.10.0/24",
    "0.0.0.0/0",
    "fd20::/48",
    "::/0",
    "2001:db8:0:0:0:0:0:0/32",
    "64:ff9b::192.0.2.1/96",
  ])
    expect(viewCidrProblem(c), c).toBeNull();
});

test("malformed prefixes are named", () => {
  expect(viewCidrProblem("10.0.0.1")).toContain("prefix such as");
  expect(viewCidrProblem("10.0.0.0/33")).toContain("at most 32");
  expect(viewCidrProblem("fd20::/129")).toContain("at most 128");
  expect(viewCidrProblem("300.0.0.0/8")).toContain("not a valid");
  expect(viewCidrProblem("1.2.3/8")).toContain("not a valid");
  expect(viewCidrProblem("fd20:::/48")).toContain("not a valid IPv6");
  expect(viewCidrProblem("1:2:3:4:5:6:7:8:9/64")).toContain("not a valid IPv6");
  expect(viewCidrProblem("10.0.0.0/x")).toContain("not a number");
});

test("IPv4-mapped IPv6 prefixes are refused with the instruction", () => {
  expect(viewCidrProblem("::ffff:10.0.0.0/104")).toContain("use IPv4 notation");
  expect(viewCidrProblem("::FFFF:a00:0/104")).toContain("use IPv4 notation");
});

test("the list is split by line and comma and must not be empty", () => {
  expect(parseViewCidrs("10.0.0.0/8\n\n 192.168.0.0/16 ,fd20::/48")).toEqual([
    "10.0.0.0/8",
    "192.168.0.0/16",
    "fd20::/48",
  ]);
  expect(validateViewCidrs("")).toContain("at least one");
  expect(validateViewCidrs("10.0.0.0/8\nnope")).toContain("nope");
  expect(validateViewCidrs("10.0.0.0/8")).toBeNull();
});

test("view names follow the label rule", () => {
  expect(validateViewName("internal-2")).toBeNull();
  expect(validateViewName("Internal")).not.toBeNull();
  expect(validateViewName("")).not.toBeNull();
  expect(validateViewName("default")).toContain("reserved");
  expect(validateViewName("a".repeat(64))).not.toBeNull();
});
