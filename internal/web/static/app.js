"use strict";

const texts = new Intl.DateTimeFormat(undefined, { dateStyle: "short", timeStyle: "medium" });

function localTimes(root) {
  for (const time of root.querySelectorAll("time[datetime]")) {
    time.title = time.dateTime;
    time.textContent = texts.format(new Date(time.dateTime));
  }
}

function showCopy(root) {
  for (const control of root.querySelectorAll("[data-copy], [data-pick-all]")) {
    control.hidden = false;
  }
}

async function copy(button) {
  const label = button.textContent;
  try {
    await navigator.clipboard.writeText(document.getElementById(button.dataset.copy).textContent);
    button.textContent = "Copied";
  } catch {
    button.textContent = "Not copied";
  }
  setTimeout(() => {
    button.textContent = label;
  }, 2000);
}

function selected(root) {
  return new Set(Array.from(root.querySelectorAll("input[name=uid]:checked"), (box) => box.value));
}

async function refresh() {
  const region = document.querySelector("[data-live]");
  const answer = await fetch(location.href, { headers: { Accept: "text/html" } });
  if (answer.redirected) {
    location.reload();
    return;
  }
  if (!answer.ok) {
    return;
  }
  const next = new DOMParser().parseFromString(await answer.text(), "text/html").querySelector("[data-live]");
  if (!next || next.innerHTML === region.dataset.source) {
    return;
  }
  const source = next.innerHTML;
  const chosen = selected(region);
  for (const box of next.querySelectorAll("input[name=uid]")) {
    box.checked = chosen.has(box.value);
  }
  const target = region.querySelector("select");
  if (target && next.querySelector("select")) {
    next.querySelector("select").value = target.value;
  }
  const open = Array.from(region.querySelectorAll("details"), (details) => details.open);
  if (region.querySelector("details[open]")) {
    Array.from(next.querySelectorAll("details"))
      .slice(-open.length)
      .forEach((details, index) => {
        details.open = open[index];
      });
  }
  localTimes(next);
  showCopy(next);
  const focused = region.contains(document.activeElement) ? document.activeElement.id : "";
  region.replaceChildren(...next.childNodes);
  region.dataset.source = source;
  if (focused) {
    document.getElementById(focused)?.focus();
  }
}

function follow() {
  let busy = false;
  let again = false;
  async function change() {
    if (busy) {
      again = true;
      return;
    }
    busy = true;
    do {
      again = false;
      try {
        await refresh();
      } catch {
        again = false;
      }
    } while (again);
    busy = false;
  }
  const events = new EventSource("/live");
  let opened = false;
  events.addEventListener("change", change);
  events.addEventListener("open", () => {
    if (opened) {
      change();
    }
    opened = true;
  });
}

document.addEventListener("click", (event) => {
  const button = event.target.closest("[data-copy]");
  if (button) {
    copy(button);
  }
});

document.addEventListener("change", (event) => {
  if (event.target.matches("[data-pick-all]")) {
    for (const box of document.querySelectorAll("input[name=uid]")) {
      box.checked = event.target.checked;
    }
  }
});

localTimes(document);
showCopy(document);
if (document.querySelector("[data-live]")) {
  follow();
}
