"use strict";

const test = require("node:test");
const assert = require("node:assert");
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const context = vm.createContext({ document: { addEventListener() {} } });
context.window = context;
for (const name of ["sha256.js", "proof-of-work.js"]) {
  const source = fs.readFileSync(path.join(__dirname, name), "utf8");
  vm.runInContext(source, context);
}

test("the vendored hash matches the platform hash", () => {
  const texts = ["", "a", "abc", "0123456789"];
  for (let length = 50; length <= 130; length++) {
    texts.push("x".repeat(length));
  }
  for (const text of texts) {
    const got = Buffer.from(context.sha256.array(text)).toString("hex");
    const want = crypto.createHash("sha256").update(text).digest("hex");
    assert.equal(got, want, `hash of ${text.length} bytes`);
  }
});

test("leading zero bits are counted across bytes", () => {
  const cases = [
    [[0xff], 0],
    [[0x80], 0],
    [[0x7f], 1],
    [[0x01], 7],
    [[0x00, 0xff], 8],
    [[0x00, 0x00, 0x10], 19],
    [[0x00, 0x00], 16],
  ];
  for (const [bytes, bits] of cases) {
    assert.equal(context.countLeadingZeroBits(bytes), bits, String(bytes));
  }
});

test("a solution has the leading zero bits it claims", () => {
  const nonce = crypto.randomBytes(32).toString("base64url");
  const solution = context.solveProofOfWork(nonce, 12);
  const sum = crypto
    .createHash("sha256")
    .update(nonce + solution)
    .digest();
  assert.equal(sum.readUInt16BE(0) >>> 4, 0, `solution ${solution}`);
});
