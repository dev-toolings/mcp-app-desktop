// Fixture of the ax backend: a window opened without focus, so what is tested
// is an app in the background, like the one a developer left open.
const { app, BrowserWindow } = require("electron");
app.whenReady().then(() => {
  const w = new BrowserWindow({ width: 760, height: 620, show: false, title: "AX Fixture" });
  w.loadFile("index.html");
  w.once("ready-to-show", () => w.showInactive());
});
app.on("window-all-closed", () => app.quit());
