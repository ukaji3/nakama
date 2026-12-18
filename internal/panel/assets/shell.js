// The browser shell (Issue #167, ADR 0032): draws the terminal with the
// vendored xterm.js and connects it to the panel over a WebSocket.
//
// Messages: binary frames carry the terminal's bytes both ways (output
// from the panel, keystrokes and pastes to it); text frames are JSON
// control messages: {"type":"resize","cols":c,"rows":r} to the panel,
// and "exit", "error" (with "message"), "gap" and "replaced" from it.
// After a lost connection the page reconnects with the number of output
// bytes it already has, for up to a minute, as the panel keeps the shell
// that long.
import { Terminal } from "./vendor/xterm/xterm.mjs";
import { FitAddon } from "./vendor/xterm/addon-fit.mjs";
import { Unicode11Addon } from "./vendor/xterm/addon-unicode11.mjs";
import { WebLinksAddon } from "./vendor/xterm/addon-web-links.mjs";

const RECONNECT_FOR_MS = 60 * 1000;

const el = document.getElementById("terminal");
const statusEl = document.getElementById("shell-status");
const againForm = document.getElementById("shell-again");
const text = (key) => el.dataset["t" + key.charAt(0).toUpperCase() + key.slice(1)] || key;
const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);

// A dark palette (VS Code's "Dark Modern" terminal colors).
const theme = {
  background: "#1e1e1e",
  foreground: "#cccccc",
  cursor: "#cccccc",
  cursorAccent: "#1e1e1e",
  selectionBackground: "#264f78",
  black: "#000000",
  red: "#cd3131",
  green: "#0dbc79",
  yellow: "#e5e510",
  blue: "#2472c8",
  magenta: "#bc3fbc",
  cyan: "#11a8cd",
  white: "#e5e5e5",
  brightBlack: "#666666",
  brightRed: "#f14c4c",
  brightGreen: "#23d18b",
  brightYellow: "#f5f543",
  brightBlue: "#3b8eea",
  brightMagenta: "#d670d6",
  brightCyan: "#29b8db",
  brightWhite: "#e5e5e5",
};

const term = new Terminal({
  // The Unicode 11 width tables (emoji and CJK) are a "proposed" API.
  allowProposedApi: true,
  cursorBlink: true,
  scrollback: 10000,
  fontSize: 14,
  // The OS's monospace fonts; CJK characters fall back to its Japanese
  // fonts and take two cells.
  fontFamily: '"Cascadia Mono", "SF Mono", Menlo, Consolas, "DejaVu Sans Mono", "Liberation Mono", ' +
    '"Noto Sans Mono CJK JP", "Noto Sans Mono", "Osaka-Mono", "MS Gothic", monospace',
  theme,
});
const fit = new FitAddon();
term.loadAddon(fit);
term.loadAddon(new Unicode11Addon());
term.unicode.activeVersion = "11";
// Links open in a new tab that cannot reach this one.
term.loadAddon(new WebLinksAddon((event, uri) => {
  window.open(uri, "_blank", "noopener,noreferrer");
}));

// Copy and paste. macOS: Cmd+C / Cmd+V are the browser's and Ctrl+C is
// ^C, as in Terminal. Elsewhere: Ctrl+C copies when text is selected
// (and sends ^C otherwise), Ctrl+Shift+C always copies; Ctrl+V and
// Ctrl+Shift+V paste. Returning false leaves the key to the browser:
// its copy and paste events reach xterm.js, which puts the selection on
// the clipboard and sends pasted text (bracketed when the program asks).
term.attachCustomKeyEventHandler((ev) => {
  if (isMac || ev.type !== "keydown" || !ev.ctrlKey || ev.altKey || ev.metaKey) {
    return true;
  }
  const key = ev.key.toLowerCase();
  if (key === "c" && ev.shiftKey) {
    copySelection();
    ev.preventDefault();
    return false;
  }
  if (key === "c" && term.hasSelection()) {
    // The browser's copy event copies the selection; clear it after
    // that so the next Ctrl+C interrupts again.
    setTimeout(() => term.clearSelection(), 0);
    return false;
  }
  if (key === "v") {
    return false;
  }
  return true;
});

function copySelection() {
  const selection = term.getSelection();
  if (selection && navigator.clipboard) {
    navigator.clipboard.writeText(selection).catch(() => {});
  }
}

term.open(el);
fit.fit();
term.focus();

let ws = null;
let received = 0; // output bytes written to the terminal
let finished = false; // the shell ended: no more reconnecting
let leaving = false; // the tab is being closed or reloaded
let lostSince = 0;
let attempt = 0;

function setStatus(state, message) {
  statusEl.dataset.state = state;
  statusEl.textContent = message ? text(state) + ": " + message : text(state);
}

function finish(state, message) {
  finished = true;
  setStatus(state, message);
  term.options.disableStdin = true;
  term.options.cursorBlink = false;
  againForm.hidden = false;
}

function send(data) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(data);
  }
}

const encoder = new TextEncoder();
term.onData((data) => send(encoder.encode(data)));
// Mouse reports in the old X10 encoding are bytes, not UTF-8 text.
term.onBinary((data) => {
  const bytes = new Uint8Array(data.length);
  for (let i = 0; i < data.length; i++) {
    bytes[i] = data.charCodeAt(i) & 0xff;
  }
  send(bytes);
});
term.onResize(({ cols, rows }) => send(JSON.stringify({ type: "resize", cols, rows })));
new ResizeObserver(() => fit.fit()).observe(el);

function control(msg) {
  switch (msg.type) {
    case "exit":
      finish("ended");
      break;
    case "error":
      finish("failed", msg.message);
      break;
    case "replaced":
      finish("replaced");
      break;
    case "gap":
      term.write("\r\n\x1b[2m(" + text("gap") + ")\x1b[0m\r\n");
      break;
  }
}

function connect() {
  const url = new URL(el.dataset.ws, location.href);
  url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
  url.searchParams.set("offset", String(received));
  url.searchParams.set("cols", String(term.cols));
  url.searchParams.set("rows", String(term.rows));
  const socket = new WebSocket(url);
  socket.binaryType = "arraybuffer";
  ws = socket;
  socket.onopen = () => {
    attempt = 0;
    lostSince = 0;
    setStatus(received > 0 ? "connected" : "connecting");
    send(JSON.stringify({ type: "resize", cols: term.cols, rows: term.rows }));
  };
  socket.onmessage = (ev) => {
    if (typeof ev.data === "string") {
      try {
        control(JSON.parse(ev.data));
      } catch (e) {
        // not a control message of this page's version
      }
      return;
    }
    const data = new Uint8Array(ev.data);
    received += data.length;
    term.write(data);
    if (!finished && statusEl.dataset.state !== "connected") {
      setStatus("connected");
    }
  };
  socket.onclose = () => {
    if (ws !== socket || finished || leaving) {
      return;
    }
    ws = null;
    if (!lostSince) {
      lostSince = Date.now();
    }
    if (Date.now() - lostSince > RECONNECT_FOR_MS) {
      finish("lost");
      return;
    }
    setStatus("reconnecting");
    attempt++;
    setTimeout(connect, Math.min(attempt, 5) * 1000);
  };
}

// Closing or reloading the tab ends the shell, so ask first.
window.addEventListener("beforeunload", (ev) => {
  if (!finished) {
    ev.preventDefault();
    ev.returnValue = "";
  }
});
window.addEventListener("pagehide", () => {
  leaving = true;
  if (ws) {
    ws.close(1001);
  }
});

connect();
