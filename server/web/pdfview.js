// SPDX-License-Identifier: MPL-2.0

(function () {
  function getVarsFromQuery() {
    var urlParams = new URLSearchParams(window.location.search);
    var varsParam = urlParams.get("vars");
    if (!varsParam) {
      return {};
    }
    try {
      var decodedVars = atob(varsParam);
      return JSON.parse(decodedVars);
    } catch (e) {
      console.warn("Failed to decode vars parameter:", e);
      return {};
    }
  }

  function getJwtFromQuery() {
    var hashParams = new URLSearchParams(window.location.hash.substring(1));
    return hashParams.get("jwt") || "";
  }

  var pathname = window.location.pathname;
  var parts = pathname.split("/");
  var dashboardId = parts[parts.length - (pathname.endsWith("/") ? 2 : 1)];

  window.shaper.dashboard({
    baseUrl: "/",
    renderMode: "pdf",
    container: document.getElementById("dashboard-container"),
    dashboardId: dashboardId,
    vars: getVarsFromQuery(),
    getJwt: function () {
      return getJwtFromQuery();
    },
    onTitleChanged: function (newTitle) {
      document.title = newTitle;
    },
  });
})();
