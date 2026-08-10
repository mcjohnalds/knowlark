// Lambda@Edge, between CloudFront and the Lambda function URL.
//
// An origin access control locks the function URL to one distribution, which
// is the only way to shut it that cannot be worked around by finding its
// address. It costs two repairs, both of which have to happen at the edge.
'use strict';

const crypto = require('crypto');

// The signature goes in the Authorization header, which is where MCP clients
// put their bearer token, so the token moves aside. Lambda also rejects any
// signature that does not cover the body, and CloudFront only hashes a body
// it is handed.
function onRequest(request) {
  const headers = request.headers;
  if (headers.authorization) {
    headers['x-forwarded-authorization'] = [
      {
        key: 'X-Forwarded-Authorization',
        value: headers.authorization[0].value,
      },
    ];
  }

  let body = Buffer.alloc(0);
  if (request.body && request.body.data) {
    const encoding = request.body.encoding === 'base64' ? 'base64' : 'utf8';
    body = Buffer.from(request.body.data, encoding);
  }
  headers['x-amz-content-sha256'] = [
    {
      key: 'x-amz-content-sha256',
      value: crypto.createHash('sha256').update(body).digest('hex'),
    },
  ];
  return request;
}

// A function URL renames WWW-Authenticate, and a client that cannot read that
// header never finds the authorization server. A CloudFront function cannot
// put it back, since viewer response functions do not run on the 401 that is
// the only response carrying it.
function onResponse(response) {
  const headers = response.headers;
  const remapped = headers['x-amzn-remapped-www-authenticate'];
  if (remapped) {
    headers['www-authenticate'] = [
      { key: 'WWW-Authenticate', value: remapped[0].value },
    ];
    delete headers['x-amzn-remapped-www-authenticate'];
  }
  return response;
}

exports.handler = async (event) => {
  const cf = event.Records[0].cf;
  if (cf.config.eventType === 'origin-response') {
    return onResponse(cf.response);
  }
  return onRequest(cf.request);
};

exports.onRequest = onRequest;
exports.onResponse = onResponse;
