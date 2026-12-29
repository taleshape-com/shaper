// SPDX-License-Identifier: MPL-2.0

(function () {
  function varsFromSearch() {
    var vars = {};
    for (var entry of new URLSearchParams(window.location.search)) {
      var key = entry[0];
      var value = entry[1];
      try {
        vars[key] = JSON.parse(decodeURIComponent(value));
      } catch (e) {
        console.warn("Failed to parse variable %s with value %s:", key, value, e);
        vars[key] = value;
      }
    }
    return vars;
  }

  var pathname = window.location.pathname;
  var parts = pathname.split("/");
  var dashboardId = parts[parts.length - (pathname.endsWith("/") ? 2 : 1)];

  var dashboard = window.shaper.dashboard({
    container: document.getElementById("dashboard-container"),
    dashboardId: dashboardId,
    vars: varsFromSearch(),
    onVarsChanged: function (newVars) {
      var url = new URL(window.location.toString());
      for (var entry of Object.entries(newVars)) {
        var key = entry[0];
        var value = entry[1];
        if (value === undefined) {
          url.searchParams.delete(key);
        } else {
          url.searchParams.set(key, encodeURIComponent(JSON.stringify(value)));
        }
      }
      history.replaceState(null, "", url);
    },
    onTitleChanged: function (newTitle) {
      document.title = newTitle;
    },
  });

  window.addEventListener("popstate", function () {
    dashboard.update({ vars: varsFromSearch() });
  });
})();
