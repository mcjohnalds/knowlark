"use strict";

const test = require("node:test");
const assert = require("node:assert");
const crypto = require("crypto");
const { handler, onRequest, onResponse } = require("./index.js");

const emptyHash = crypto.createHash("sha256").update("").digest("hex");

function hashOf(request) {
  return request.headers["x-amz-content-sha256"][0].value;
}

test("a body is hashed as the origin will read it", () => {
  const body = '{"jsonrpc":"2.0","method":"tools/list"}';
  const request = onRequest({
    headers: {},
    body: { encoding: "base64", data: Buffer.from(body).toString("base64") },
  });
  const want = crypto.createHash("sha256").update(body).digest("hex");
  assert.equal(hashOf(request), want);
});

test("a plain text body hashes the same as its base64 twin", () => {
  const body = "hello";
  const asText = onRequest({
    headers: {},
    body: { encoding: "text", data: body },
  });
  const asBase64 = onRequest({
    headers: {},
    body: { encoding: "base64", data: Buffer.from(body).toString("base64") },
  });
  assert.equal(hashOf(asText), hashOf(asBase64));
});

test("no body hashes as an empty one", () => {
  assert.equal(hashOf(onRequest({ headers: {} })), emptyHash);
  assert.equal(
    hashOf(onRequest({ headers: {}, body: { encoding: "text", data: "" } })),
    emptyHash,
  );
});

test("a body too big to hash is refused, not mis-signed", () => {
  const response = onRequest({
    headers: {},
    body: { encoding: "text", data: "x".repeat(10), inputTruncated: true },
  });
  assert.equal(response.status, "413");
  assert.equal(response.headers["x-amz-content-sha256"], undefined);
  assert.match(JSON.parse(response.body).error, /1 MB/);
});

test("the bearer token moves out of the way of the signature", () => {
  const request = onRequest({
    headers: {
      authorization: [{ key: "Authorization", value: "Bearer abc" }],
    },
  });
  assert.equal(
    request.headers["x-forwarded-authorization"][0].value,
    "Bearer abc",
  );
  assert.equal(
    request.headers["x-forwarded-authorization"][0].key,
    "X-Forwarded-Authorization",
  );
});

test("a request with no token gains no forwarded header", () => {
  const request = onRequest({ headers: {} });
  assert.equal(request.headers["x-forwarded-authorization"], undefined);
});

test("the viewer address travels to the origin", () => {
  const request = onRequest({
    headers: {
      "x-client-ip": [{ key: "X-Client-Ip", value: "10.0.0.1" }],
    },
    clientIp: "203.0.113.7",
  });
  assert.equal(request.headers["x-client-ip"][0].value, "203.0.113.7");
  assert.equal(request.headers["x-client-ip"][0].key, "X-Client-Ip");
});

test("the renamed challenge goes back under its own name", () => {
  const challenge = 'Bearer resource_metadata="https://x/.well-known"';
  const response = onResponse({
    headers: {
      "x-amzn-remapped-www-authenticate": [
        { key: "x-amzn-Remapped-www-authenticate", value: challenge },
      ],
    },
  });
  assert.equal(response.headers["www-authenticate"][0].value, challenge);
  assert.equal(response.headers["www-authenticate"][0].key, "WWW-Authenticate");
  assert.equal(response.headers["x-amzn-remapped-www-authenticate"], undefined);
});

test("a response without the challenge is left alone", () => {
  const headers = {
    "content-type": [{ key: "Content-Type", value: "text/plain" }],
  };
  const response = onResponse({ headers });
  assert.deepEqual(response.headers, headers);
});

test("the handler picks the repair by event type", async () => {
  const response = await handler({
    Records: [
      {
        cf: {
          config: { eventType: "origin-response" },
          response: {
            headers: {
              "x-amzn-remapped-www-authenticate": [
                { key: "x-amzn-Remapped-www-authenticate", value: "Bearer x" },
              ],
            },
          },
        },
      },
    ],
  });
  assert.equal(response.headers["www-authenticate"][0].value, "Bearer x");

  const request = await handler({
    Records: [
      {
        cf: {
          config: { eventType: "origin-request" },
          request: { headers: {} },
        },
      },
    ],
  });
  assert.equal(hashOf(request), emptyHash);
});
