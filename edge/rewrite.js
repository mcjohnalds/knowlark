function handler(event) {
  var request = event.request;
  var uri = request.uri;

  if (uri.charAt(uri.length - 1) === "/") {
    request.uri = uri + "index.html";
    return request;
  }

  var name = uri.substring(uri.lastIndexOf("/") + 1);
  if (name.indexOf(".") === -1) {
    request.uri = uri + ".html";
  }

  return request;
}
