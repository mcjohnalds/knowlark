// The CloudFront signature needs the Authorization header, so the caller's
// bearer token moves to X-Forwarded-Authorization. The signature also covers
// the body, so this function adds x-amz-content-sha256. On the way back, the
// function URL renames WWW-Authenticate, and this function renames it back.
"use strict";

const crypto = require("crypto");

function onRequest(request) {
  const headers = request.headers;
  if (headers.authorization) {
    headers["x-forwarded-authorization"] = [
      {
        key: "X-Forwarded-Authorization",
        value: headers.authorization[0].value,
      },
    ];
  }

  let body = Buffer.alloc(0);
  if (request.body && request.body.data) {
    const encoding = request.body.encoding === "base64" ? "base64" : "utf8";
    body = Buffer.from(request.body.data, encoding);
  }
  headers["x-amz-content-sha256"] = [
    {
      key: "x-amz-content-sha256",
      value: crypto.createHash("sha256").update(body).digest("hex"),
    },
  ];
  return request;
}

function onResponse(response) {
  const headers = response.headers;
  const remapped = headers["x-amzn-remapped-www-authenticate"];
  if (remapped) {
    headers["www-authenticate"] = [
      { key: "WWW-Authenticate", value: remapped[0].value },
    ];
    delete headers["x-amzn-remapped-www-authenticate"];
  }
  return response;
}

exports.handler = async (event) => {
  const cf = event.Records[0].cf;
  if (cf.config.eventType === "origin-response") {
    return onResponse(cf.response);
  }
  return onRequest(cf.request);
};

exports.onRequest = onRequest;
exports.onResponse = onResponse;
