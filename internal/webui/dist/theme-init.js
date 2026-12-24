try {
  var t = localStorage.getItem("hutch.console.theme");
  if (t === "light" || t === "dark") {
    document.documentElement.setAttribute("data-theme", t);
    var m = document.querySelector('meta[name="theme-color"]');
    if (m) m.setAttribute("content", t === "light" ? "#ffffff" : "#000000");
  }
} catch (e) {}
