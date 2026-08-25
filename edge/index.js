"use strict";

const crypto = require("crypto");

function onRequest(request) {
  if (request.body && request.body.inputTruncated) {
    return newTooLargeResponse();
  }

  const headers = request.headers;
  if (headers.authorization) {
    headers["x-forwarded-authorization"] = [
      {
        key: "X-Forwarded-Authorization",
        value: headers.authorization[0].value,
      },
    ];
  }

  if (request.clientIp) {
    headers["x-client-ip"] = [{ key: "X-Client-Ip", value: request.clientIp }];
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

function newTooLargeResponse() {
  return {
    status: "413",
    statusDescription: "Payload Too Large",
    headers: {
      "content-type": [{ key: "Content-Type", value: "application/json" }],
    },
    body: JSON.stringify({ error: "The request body must be under 1 MB." }),
  };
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
