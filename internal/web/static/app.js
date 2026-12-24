// hermitator's client side: live views over server-sent events, the
// terminal, and a few conveniences. Pages work without it; this makes
// them live.
"use strict";

const mounted = new Set();

const mounts = {
  log: mountLog,
  status: mountStatus,
  pair: mountPair,
  codex: mountCodex,
  claude: mountClaude,
  terminal: mountTerminal,
  browser: mountBrowser,
};

function mountAll(root) {
  for (const el of root.querySelectorAll("[data-mount]")) {
    if (el._unmount) continue;
    const fn = mounts[el.dataset.mount];
    if (!fn) continue;
    el._unmount = () => {};
    Promise.resolve(fn(el)).then((unmount) => {
      if (unmount) el._unmount = unmount;
    });
    mounted.add(el);
  }
}

// htmx swaps pages in place, so anything holding a connection has to be
// shut down when its element leaves the document.
function unmountGone() {
  for (const el of mounted) {
    if (!document.contains(el)) {
      el._unmount();
      mounted.delete(el);
    }
  }
}

document.addEventListener("DOMContentLoaded", () => mountAll(document));
document.addEventListener("htmx:load", (e) => mountAll(e.detail.elt));
document.addEventListener("htmx:afterSwap", unmountGone);
window.addEventListener("pagehide", () => mounted.forEach((el) => el._unmount()));

// Forms marked data-reset clear themselves after a successful submit.
document.addEventListener("htmx:afterRequest", (e) => {
  const form = e.detail.elt;
  if (form.matches?.("form[data-reset]") && e.detail.successful) form.reset();
});

// A form with model choices shows the set for the selected harness and
// provider, and whether that provider has its key.
function showModels(form) {
  const harness = form.querySelector('input[name="harness"]:checked')?.value;
  const provider = form.querySelector('input[name="provider"]:checked')?.value;
  for (const set of form.querySelectorAll(".model-set")) {
    set.hidden = set.dataset.harness !== harness || (harness === "pi" && set.dataset.provider !== provider);
  }
  for (const hint of form.querySelectorAll("[data-provider-hint]")) {
    hint.hidden = hint.dataset.providerHint !== provider;
  }
}

// Forms marked data-track show unsaved changes: each changed field is
// marked, and Save only works once there is something to save. The
// browser keeps the values the page was served with as the defaults.
function changed(el) {
  if (el.type === "radio" || el.type === "checkbox") return el.checked !== el.defaultChecked;
  if (el.type === "hidden" || el.type === "submit" || el.type === "reset" || el.tagName === "BUTTON") return false;
  return el.value !== el.defaultValue;
}

function track(form) {
  for (const field of form.querySelectorAll(".field")) {
    field.classList.toggle("changed", [...field.querySelectorAll("input, textarea")].some(changed));
  }
  const dirty = [...form.elements].some(changed);
  form.classList.toggle("dirty", dirty);
  for (const b of form.querySelectorAll("[data-save]")) b.disabled = !dirty;
}

function trackAll(root) {
  const forms = [...root.querySelectorAll("form[data-track]")];
  if (root.matches?.("form[data-track]")) forms.push(root);
  forms.forEach(track);
}

document.addEventListener("DOMContentLoaded", () => trackAll(document));
document.addEventListener("htmx:load", (e) => trackAll(e.detail.elt));

document.addEventListener("change", (e) => {
  const form = e.target.form;
  if (!form) return;
  if (e.target.matches('input[name="harness"], input[name="provider"]')) showModels(form);
  if (e.target.value === "+other") e.target.closest(".model-set")?.querySelector(".other")?.focus();
  if (form.matches("[data-track]")) track(form);
});

document.addEventListener("input", (e) => {
  if (e.target.form?.matches("[data-track]")) track(e.target.form);
});

// A select marked data-keep holds its choice when its form is reset, as
// the console's conversation picker does each time a message is sent.
document.addEventListener("change", (e) => {
  if (!e.target.matches("select[data-keep]")) return;
  for (const o of e.target.options) o.defaultSelected = o.selected;
});

// "reset" fires before the fields go back, so look once they have.
document.addEventListener("reset", (e) => {
  const form = e.target;
  setTimeout(() => {
    for (const t of form.querySelectorAll("textarea")) t.style.height = "";
    showModels(form);
    if (form.matches("[data-track]")) track(form);
  });
});

// Offer the browser's own time zone where one is asked for.
function offerTimezone(root) {
  const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
  for (const b of root.querySelectorAll?.("[data-browser-tz]") ?? []) {
    const input = b.closest("form")?.querySelector("[data-tz-input]");
    if (!tz || !input || input.value === tz) continue;
    b.textContent = `Use this browser's: ${tz}`;
    b.hidden = false;
    b.onclick = () => {
      input.value = tz;
      input.dispatchEvent(new Event("input", { bubbles: true }));
      b.hidden = true;
    };
  }
}
document.addEventListener("DOMContentLoaded", () => offerTimezone(document));
document.addEventListener("htmx:load", (e) => offerTimezone(e.detail.elt));

// Cmd/Ctrl+Enter sends from a textarea.
document.addEventListener("keydown", (e) => {
  if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && e.target.matches("textarea")) {
    e.preventDefault();
    e.target.form?.requestSubmit();
  }
});

// Click to copy: a .copy element copies its text, a [data-copy] button
// copies the attribute.
document.addEventListener("click", async (e) => {
  const el = e.target.closest(".copy, [data-copy]");
  if (!el) return;
  try {
    await navigator.clipboard.writeText(el.dataset.copy ?? el.textContent.trim());
    el.classList.add("copied");
    setTimeout(() => el.classList.remove("copied"), 1200);
  } catch {}
});

// Destructive actions ask first. A form marked data-confirm opens a dialog
// with its title, its <template data-confirm-body>, and the confirm
// button's label. With data-confirm-type, the button stays off until that
// text is typed, and the form sends it as data-confirm-field for the
// server to check too. data-confirm-when names a selector that must match
// for the form to ask at all, such as a changed harness.
document.addEventListener(
  "submit",
  (e) => {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || form.dataset.confirm === undefined) return;
    if (form._confirmed) {
      form._confirmed = false;
      return;
    }
    if (form.dataset.confirmWhen && !form.querySelector(form.dataset.confirmWhen)) return;
    const dialog = document.querySelector("[data-confirm-dialog]");
    if (!dialog) return;
    // Capturing at the document, this runs before htmx sees the submit.
    e.preventDefault();
    e.stopImmediatePropagation();
    ask(dialog, form, e.submitter);
  },
  true,
);

function ask(dialog, form, submitter) {
  const $ = (sel) => dialog.querySelector(sel);
  const want = form.dataset.confirmType;
  const ok = $("[data-ok]");
  const input = $("[data-type-input]");
  $("[data-title]").textContent = form.dataset.confirmTitle || "Are you sure?";
  const body = form.querySelector("template[data-confirm-body]");
  $("[data-body]").replaceChildren(body ? body.content.cloneNode(true) : "");
  // Parts of the explanation that take a moment to find out, such as
  // unpushed commits, load once the dialog is open.
  for (const el of $("[data-body]").querySelectorAll("[data-load]")) {
    fetch(el.dataset.load, { headers: { "HX-Request": "true" } })
      .then((r) => (r.ok ? r.text() : Promise.reject(new Error(r.statusText))))
      .then((html) => (el.innerHTML = html))
      .catch(() => (el.innerHTML = "<li>Could not check for unsaved work.</li>"));
  }
  ok.textContent = form.dataset.confirm || "Confirm";
  $("[data-type]").hidden = !want;
  $("[data-type-label]").textContent = form.dataset.confirmTypeLabel || `Type ${want} to confirm.`;
  input.value = "";
  const check = () => (ok.disabled = Boolean(want) && input.value.trim() !== want);
  input.oninput = check;
  check();
  dialog.returnValue = "";
  dialog.onclose = () => {
    if (dialog.returnValue !== "ok") return;
    const name = form.dataset.confirmField;
    if (name) {
      let proof = form.querySelector(`input[type="hidden"][name="${name}"]`);
      if (!proof) form.append((proof = h("input", { type: "hidden", name })));
      proof.value = input.value.trim();
    }
    form._confirmed = true;
    form.requestSubmit(submitter ?? undefined);
  };
  dialog.showModal();
  // Cancel has the focus, so Enter on its own never destroys anything.
  (want ? input : $("[data-cancel]")).focus();
}

// A click on the backdrop cancels.
document.addEventListener("click", (e) => {
  if (e.target.matches?.("dialog.modal[open]")) e.target.close();
});

// The flash message is a toast. One saying something worked leaves on its
// own; one saying it did not stays until dismissed.
function toast(root) {
  for (const t of root.querySelectorAll?.("[data-toast]") ?? []) {
    if (t._ready) continue;
    t._ready = true;
    const leave = () => {
      t.classList.add("leaving");
      setTimeout(() => t.remove(), 300);
    };
    if (!t.classList.contains("toast-error")) setTimeout(leave, 5000);
    t.querySelector("[data-dismiss]")?.addEventListener("click", leave);
  }
}
document.addEventListener("DOMContentLoaded", () => toast(document));
document.addEventListener("htmx:load", (e) => toast(e.detail.elt.ownerDocument ?? document));

function toastError(text) {
  const t = document.querySelector("template[data-toast-error]")?.content.firstElementChild?.cloneNode(true);
  if (!t) return;
  t.querySelector("span").textContent = text;
  for (const old of document.querySelectorAll("body > [data-toast]")) old.remove();
  document.body.append(t);
  toast(document);
}

// htmx ignores a response that is an error, so a click that fails would
// look like a click that did nothing. A whole page saying why is shown; a
// line of text, or an answer to a form that stays put, becomes a toast.
// Parts of a page that refresh themselves fail quietly and try again.
document.addEventListener("htmx:beforeSwap", (e) => {
  const { xhr, boosted, elt } = e.detail;
  if (!boosted || xhr.status < 400) return;
  const html = (xhr.getResponseHeader("Content-Type") || "").startsWith("text/html");
  if (html && elt.getAttribute("hx-swap") !== "none") {
    e.detail.shouldSwap = true;
    e.detail.isError = false;
    return;
  }
  const said = html
    ? new DOMParser().parseFromString(xhr.responseText, "text/html").querySelector("[data-error]")?.textContent
    : xhr.responseText.trim();
  toastError(said && said.length < 400 ? said : "That did not work. Try again.");
});
for (const lost of ["htmx:sendError", "htmx:timeout"]) {
  document.addEventListener(lost, (e) => {
    if (e.detail.boosted) toastError("Could not reach hermitator. Check your connection and try again.");
  });
}

// While a form is on its way its button spins and cannot be pressed again:
// waking an agent can take seconds.
document.addEventListener("submit", (e) => (e.target._button = e.submitter), true);
document.addEventListener("htmx:beforeRequest", (e) => {
  const form = e.detail.elt;
  if (!(form instanceof HTMLFormElement)) return;
  const b = form._button ?? form.querySelector("button:not([type=button], [type=reset])");
  if (!b) return;
  form._pending = b;
  b.disabled = true;
  b.classList.add("pending");
});
document.addEventListener("htmx:afterRequest", (e) => {
  const form = e.detail.elt;
  const b = form._pending;
  if (!b) return;
  form._pending = null;
  b.disabled = false;
  b.classList.remove("pending");
  if (form.matches("[data-track]")) track(form);
});

// On a phone the tabs scroll sideways; bring the current one into view.
function showTab(root) {
  for (const a of root.querySelectorAll?.('.tabs [aria-current="page"]') ?? []) {
    const bar = a.parentElement;
    if (bar.scrollWidth > bar.clientWidth) bar.scrollLeft = a.offsetLeft - (bar.clientWidth - a.offsetWidth) / 2;
  }
}
document.addEventListener("DOMContentLoaded", () => showTab(document));
document.addEventListener("htmx:load", (e) => showTab(e.detail.elt));

// The message box grows with what you type.
document.addEventListener("input", (e) => {
  if (!e.target.matches(".composer textarea")) return;
  e.target.style.height = "auto";
  e.target.style.height = `${e.target.scrollHeight}px`;
});

function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === "class") el.className = v;
    else el.setAttribute(k, v);
  }
  el.append(...children.filter((c) => c != null));
  return el;
}

function data(e) {
  try {
    return JSON.parse(e.data);
  } catch {
    return null;
  }
}

// The server says what an agent is doing when the page connects, and after
// every change; every place that shows it follows.
function showStatus(st) {
  for (const el of document.querySelectorAll("[data-agent-state]")) {
    el.title = st.detail;
    el.replaceChildren(h("span", { class: `state state-${st.label}` }, st.label[0].toUpperCase() + st.label.slice(1)));
  }
  for (const el of document.querySelectorAll("[data-agent-detail]")) el.textContent = st.detail;
  // Wake, Sleep and Stop turn each show only when they would do something.
  for (const el of document.querySelectorAll("[data-when]")) el.hidden = !el.dataset.when.split(" ").includes(st.label);
}

function mountStatus(el) {
  const src = new EventSource(el.dataset.src);
  src.addEventListener("status", (e) => {
    const st = data(e);
    if (st) showStatus(st);
  });
  return () => src.close();
}

function mountLog(el) {
  const src = new EventSource(el.dataset.src);
  const note = el.parentElement.querySelector("[data-log-note]");
  const form = el.parentElement.querySelector(".composer");
  let status = { label: "asleep", busy: false, queued: 0 };
  // Messages sent from the box that no turn has taken up yet.
  let sent = 0;
  let offline = false;

  const add = (kind, ...body) => {
    el.querySelector(".empty-log")?.remove();
    const when = new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23" });
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
    el.append(h("div", { class: `entry ${kind}` }, h("span", { class: "when" }, when), h("div", { class: "body" }, ...body)));
    while (el.children.length > 300) el.firstElementChild.remove();
    if (atBottom) el.scrollTop = el.scrollHeight;
  };
  const say = () => {
    let text = "";
    if (offline) text = "Lost the connection to hermitator. Reconnecting…";
    else if (sent && status.queued) text = "Sent. It waits for the current turn to finish.";
    else if (sent) text = status.label === "asleep" ? "Sent. Waking the agent…" : "Sent. Starting…";
    note.textContent = text;
    note.hidden = !text;
  };
  const refreshTurns = () => window.htmx?.trigger(document.body, "turns");

  src.addEventListener("status", (e) => {
    const st = data(e);
    if (!st) return;
    // Back after a gap: whatever ended meanwhile is in the list of turns.
    if (offline) refreshTurns();
    offline = false;
    status = st;
    showStatus(st);
    say();
  });
  src.addEventListener("error", () => {
    if (src.readyState === EventSource.CLOSED) {
      offline = false;
      note.textContent = "Live updates have stopped. Reload the page to see them again.";
      note.hidden = false;
      return;
    }
    offline = true;
    say();
  });
  const begun = (ev) => {
    sent = 0;
    say();
    add("turn", ev.input || "(attachment)");
  };
  src.addEventListener("turn_start", (e) => {
    const ev = data(e);
    if (!ev) return;
    begun(ev);
    refreshTurns();
  });
  src.addEventListener("steer", (e) => {
    const ev = data(e);
    if (ev) begun(ev);
  });
  src.addEventListener("event", (e) => {
    const ev = data(e)?.event;
    if (!ev) return;
    switch (ev.type) {
      case "started":
        if (ev.model) add("meta muted", `model ${ev.model}`);
        break;
      case "tool":
        add("tool", h("span", { class: "name" }, ev.tool), ev.detail ? " " + ev.detail : "");
        break;
      case "text":
        add("text", ev.text);
        break;
      case "sent":
        add("sent", "📎 sent " + ev.text.replace(/^\d+-/, ""));
        break;
    }
  });
  const ended = { error: "Failed", aborted: "Stopped", interrupted: "Interrupted" };
  src.addEventListener("turn_end", (e) => {
    const ev = data(e);
    if (!ev) return;
    sent = 0;
    say();
    const how = ended[ev.status];
    add(`end end-${ev.status}`, how ? how + (ev.output && ev.status !== "aborted" ? `: ${ev.output}` : ".") : ev.output || "(no reply)");
    refreshTurns();
  });
  const onSent = (e) => {
    if (e.detail.elt !== form || !e.detail.successful) return;
    sent++;
    say();
  };
  document.addEventListener("htmx:afterRequest", onSent);
  return () => {
    document.removeEventListener("htmx:afterRequest", onSent);
    src.close();
  };
}

function mountPair(el) {
  const src = new EventSource(el.dataset.src);
  const $ = (sel) => el.querySelector(sel);
  const qr = $("[data-qr]");
  const code = $("[data-code]");
  const say = (text, bad) => {
    $("[data-status]").textContent = text;
    $("[data-status]").classList.toggle("error", Boolean(bad));
  };
  const form = $("[data-pair-phone]");
  const button = form.querySelector("button");
  let over = false;

  src.addEventListener("qr", (e) => {
    const ev = data(e);
    if (ev && !over) qr.replaceChildren(h("img", { src: ev.qr, alt: "WhatsApp pairing code", width: 320, height: 320 }));
  });
  const showCode = (text) => {
    code.textContent = text;
    code.closest("[data-code-box]").hidden = false;
  };
  src.addEventListener("code", (e) => showCode(data(e).code));
  // Once it is over, no code on the page works any more: take them away
  // and leave one thing to press.
  const end = (text) => {
    over = true;
    src.close();
    qr.replaceChildren(h("p", {}, "This code no longer works."));
    $("[data-qr-hint]").hidden = true;
    code.closest("[data-code-box]").hidden = true;
    button.disabled = true;
    say("");
    $("[data-ended-text]").textContent = text;
    $("[data-ended]").hidden = false;
    $("[data-ended]").scrollIntoView({ block: "nearest" });
  };
  src.addEventListener("success", () => {
    over = true;
    src.close();
    qr.replaceChildren(h("p", {}, "Linked."));
    $("[data-linked]").hidden = false;
    say("");
    setTimeout(() => (location.href = "/accounts"), 900);
  });
  // EventSource also fires "error" for dropped connections; ours carry
  // data. A closed one means the server no longer knows this pairing.
  src.addEventListener("error", (e) => {
    if (e.data) end(data(e).message);
    else if (src.readyState === EventSource.CLOSED && !over) end("This pairing has ended. Start again.");
  });

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    say("Asking WhatsApp for a code…");
    button.disabled = true;
    try {
      const res = await fetch(form.action, { method: "POST", body: new FormData(form) });
      const text = (await res.text()).trim();
      if (res.ok) {
        showCode(text);
        say("Type this code on your phone.");
      } else {
        say(text, true);
      }
    } catch {
      say("Could not reach hermitator. Check your connection and try again.", true);
    }
    button.disabled = over;
  });
  return () => src.close();
}

function mountCodex(el) {
  const start = el.querySelector("[data-start]");
  const device = el.querySelector("[data-device]");
  const message = el.querySelector("[data-message]");
  let src;
  start.addEventListener("click", () => {
    start.disabled = true;
    message.classList.remove("error");
    message.textContent = "Starting the login inside your sandbox…";
    src = new EventSource(el.dataset.src);
    src.addEventListener("device_code", (e) => {
      const ev = data(e);
      const link = device.querySelector("[data-url]");
      link.href = ev.verification_uri;
      link.textContent = ev.verification_uri;
      device.querySelector("[data-user-code]").textContent = ev.user_code;
      device.hidden = false;
      message.textContent = "";
    });
    src.addEventListener("info", (e) => (message.textContent = data(e).message));
    src.addEventListener("done", () => {
      src.close();
      message.textContent = "ChatGPT is connected.";
      setTimeout(() => location.reload(), 800);
    });
    src.addEventListener("error", (e) => {
      if (!e.data) return;
      src.close();
      device.hidden = true;
      start.disabled = false;
      message.textContent = data(e).message;
      message.classList.add("error");
    });
  });
  return () => src?.close();
}

// The Claude sign-in: the stream gives the link and the login's ID, the
// code pasted from the sign-in page goes back by POST, and the stream says
// whether it worked.
function mountClaude(el) {
  const start = el.querySelector("[data-start]");
  const signin = el.querySelector("[data-signin]");
  const form = el.querySelector("[data-code-form]");
  const message = el.querySelector("[data-message]");
  let src, login;
  const say = (text, bad) => {
    message.textContent = text;
    message.classList.toggle("error", Boolean(bad));
  };
  const reset = (text) => {
    src?.close();
    signin.hidden = true;
    start.disabled = false;
    form.querySelector("button").disabled = false;
    say(text, true);
  };
  start.addEventListener("click", () => {
    start.disabled = true;
    say(el.dataset.starting || "Starting claude setup-token inside your sandbox…");
    src = new EventSource(el.dataset.src);
    src.addEventListener("url", (e) => {
      const ev = data(e);
      // The stream's work is done. Closed now, it cannot reconnect while
      // the user is on the sign-in page, which would start another login
      // the code would not fit. The outcome comes back from the code.
      src.close();
      login = ev.login;
      signin.querySelector("[data-url]").href = ev.verification_uri;
      signin.hidden = false;
      say("");
      form.querySelector("input").focus();
    });
    src.addEventListener("error", (e) => {
      if (!e.data) return;
      reset(data(e).message);
    });
  });
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const body = new URLSearchParams({ login, code: form.elements.code.value });
    form.querySelector("button").disabled = true;
    say("Checking the code…");
    let res;
    try {
      res = await fetch(el.dataset.code, { method: "POST", body });
    } catch {
      form.querySelector("button").disabled = false;
      say("Could not reach hermitator; check your connection and press Connect again.", true);
      return;
    }
    if (res.ok) {
      signin.hidden = true;
      say(el.dataset.connected || "Claude is connected.");
      setTimeout(() => location.reload(), 800);
      return;
    }
    const text = (await res.text()).trim();
    if (res.status === 400) {
      form.querySelector("button").disabled = false;
      say(text, true);
    } else {
      reset(text);
    }
  });
  return () => src?.close();
}

function loadScript(url) {
  return new Promise((resolve, reject) => {
    if (document.querySelector(`script[src="${url}"]`)) return resolve();
    const s = h("script", { src: url });
    s.onload = resolve;
    s.onerror = reject;
    document.head.append(s);
  });
}

// The agent's browser: the server streams JPEGs of the page and takes
// taps, scrolls and typing back (see internal/browser.Relay). Taps go as
// fractions of the picture, so they land right whatever its scale.
function mountBrowser(el) {
  const canvas = el.querySelector("[data-screen]");
  const keys = el.querySelector("[data-keys]");
  const address = el.querySelector("[data-url]");
  const tabs = el.querySelector("[data-tabs]");
  const message = el.querySelector("[data-message]");
  const cover = el.querySelector("[data-cover]");
  const again = el.querySelector("[data-reconnect]");
  const waking = message.textContent;
  const ctx2d = canvas.getContext("2d");
  const scheme = location.protocol === "https:" ? "wss:" : "ws:";
  let ws;
  let gone = false;
  const send = (msg) => ws?.readyState === WebSocket.OPEN && ws.send(JSON.stringify(msg));

  const size = () => {
    const width = Math.round(canvas.parentElement.clientWidth);
    const height = Math.max(360, Math.round(window.innerHeight - canvas.getBoundingClientRect().top - 120));
    const scale = Math.min(3, Math.max(1, window.devicePixelRatio || 1));
    canvas.style.width = width + "px";
    canvas.style.height = height + "px";
    canvas.width = Math.round(width * scale);
    canvas.height = Math.round(height * scale);
    send({ type: "size", width, height, scale });
  };
  let resizing;
  const onResize = () => {
    clearTimeout(resizing);
    resizing = setTimeout(size, 250);
  };

  let drawing = false;
  const onMessage = async (e) => {
    if (typeof e.data !== "string") {
      // Only the newest frame matters; one still decoding is skipped past.
      if (drawing) return;
      drawing = true;
      try {
        const img = await createImageBitmap(e.data);
        ctx2d.drawImage(img, 0, 0, canvas.width, canvas.height);
        img.close();
        cover.hidden = true;
      } catch {}
      drawing = false;
      return;
    }
    const ev = JSON.parse(e.data);
    if (ev.type === "error") {
      failure = ev.message;
      message.textContent = ev.message;
      cover.hidden = false;
    } else if (ev.type === "page") {
      if (document.activeElement !== address) address.value = ev.url === "about:blank" ? "" : ev.url;
      tabs.replaceChildren(...ev.tabs.map((t) => {
        const o = h("option", { value: t.id }, t.title || t.url || "New tab");
        o.selected = t.current;
        return o;
      }));
      tabs.hidden = ev.tabs.length < 2;
    }
  };
  // Until there is a picture, and again once the connection is lost, the
  // screen says what is going on instead of showing a blank or stale page.
  let failure = "";
  const connect = () => {
    failure = "";
    message.textContent = waking;
    again.hidden = true;
    cover.hidden = false;
    ws = new WebSocket(`${scheme}//${location.host}${el.dataset.src}`);
    ws.binaryType = "blob";
    ws.onopen = () => size();
    ws.onmessage = onMessage;
    ws.onclose = () => {
      if (gone) return;
      message.textContent = failure || "Disconnected from the browser.";
      again.hidden = false;
      cover.hidden = false;
    };
  };
  connect();
  size();
  again.addEventListener("click", connect);

  // A tap clicks; a drag scrolls the page under it.
  let start = null;
  const at = (e) => {
    const r = canvas.getBoundingClientRect();
    return { x: (e.clientX - r.left) / r.width, y: (e.clientY - r.top) / r.height, cy: e.clientY };
  };
  canvas.addEventListener("pointerdown", (e) => {
    start = { ...at(e), last: e.clientY, moved: false };
    canvas.setPointerCapture(e.pointerId);
  });
  canvas.addEventListener("pointermove", (e) => {
    if (!start) return;
    if (Math.abs(e.clientY - start.cy) > 8) start.moved = true;
    if (start.moved) {
      send({ type: "scroll", x: start.x, y: start.y, dy: start.last - e.clientY });
      start.last = e.clientY;
    }
  });
  canvas.addEventListener("pointerup", (e) => {
    if (start && !start.moved) {
      const p = at(e);
      send({ type: "tap", x: p.x, y: p.y });
      // With a mouse, typing goes straight to the page; on a phone the
      // keyboard waits for the Keyboard button, or every tap would raise it.
      if (e.pointerType === "mouse") keys.focus({ preventScroll: true });
    }
    start = null;
  });
  canvas.addEventListener("wheel", (e) => {
    e.preventDefault();
    const p = at(e);
    send({ type: "scroll", x: p.x, y: p.y, dy: e.deltaY });
  }, { passive: false });

  // The hidden field only collects typing; it is emptied as it goes.
  const special = new Set(["Enter", "Backspace", "Tab", "Escape", "Delete", "ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown"]);
  keys.addEventListener("keydown", (e) => {
    if (special.has(e.key) && !keys.value) {
      e.preventDefault();
      send({ type: "key", key: e.key });
    }
  });
  keys.addEventListener("input", () => {
    if (keys.value) send({ type: "text", text: keys.value });
    keys.value = "";
  });
  el.querySelector("[data-type]").addEventListener("click", () => keys.focus({ preventScroll: true }));
  for (const b of el.querySelectorAll("[data-key]")) b.addEventListener("click", () => send({ type: "key", key: b.dataset.key }));
  el.querySelector("[data-back]").addEventListener("click", () => send({ type: "back" }));
  el.querySelector("[data-reload]").addEventListener("click", () => send({ type: "reload" }));
  el.querySelector("[data-bar]").addEventListener("submit", (e) => {
    e.preventDefault();
    send({ type: "navigate", url: address.value });
    address.blur();
  });
  tabs.addEventListener("change", () => send({ type: "tab", id: tabs.value }));
  window.addEventListener("resize", onResize);
  return () => {
    gone = true;
    window.removeEventListener("resize", onResize);
    ws.close();
  };
}

async function mountTerminal(el) {
  const screen = el.querySelector("[data-screen]");
  const status = el.querySelector("[data-conn]");
  const again = el.querySelector("[data-reconnect]");
  const waking = status.textContent;
  try {
    await loadScript(el.dataset.xterm);
    await loadScript(el.dataset.fit);
  } catch {
    status.textContent = "Could not load the terminal. Reload the page.";
    return;
  }
  if (!document.contains(el)) return;
  const term = new Terminal({
    cursorBlink: true,
    fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono"),
    fontSize: 14,
    theme: {
      background: "#0b0d0f",
      scrollbarSliderBackground: "rgba(255, 255, 255, 0.12)",
      scrollbarSliderHoverBackground: "rgba(255, 255, 255, 0.22)",
      scrollbarSliderActiveBackground: "rgba(255, 255, 255, 0.3)",
    },
  });
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(screen);
  fit.fit();

  const scheme = location.protocol === "https:" ? "wss:" : "ws:";
  const encoder = new TextEncoder();
  let ws;
  let gone = false;
  const resize = () => {
    fit.fit();
    if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "resize", cols: term.cols, rows: term.rows }));
  };
  const connect = () => {
    again.hidden = true;
    status.textContent = waking;
    ws = new WebSocket(`${scheme}//${location.host}${el.dataset.src}`);
    ws.binaryType = "arraybuffer";
    let shell = false;
    ws.onopen = () => {
      resize();
      term.focus();
    };
    ws.onmessage = (e) => {
      if (!shell) status.textContent = "Connected.";
      shell = true;
      term.write(new Uint8Array(e.data));
    };
    ws.onclose = () => {
      if (gone) return;
      term.write("\r\n");
      status.textContent = shell ? "Disconnected. The shell has ended." : "Could not connect to the sandbox.";
      again.hidden = false;
    };
  };
  connect();
  again.addEventListener("click", () => {
    term.reset();
    connect();
  });
  term.onData((d) => ws.readyState === WebSocket.OPEN && ws.send(encoder.encode(d)));
  window.addEventListener("resize", resize);
  return () => {
    gone = true;
    window.removeEventListener("resize", resize);
    ws.close();
    term.dispose();
  };
}
