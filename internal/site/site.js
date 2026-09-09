if (window.location.pathname === "/start") {
  sendStartEvent();
}

async function sendStartEvent() {
  const key = "start-event";
  let event;
  try {
    event = JSON.parse(sessionStorage.getItem(key));
  } catch {}
  if (event && Date.now() - event.at > 24 * 60 * 60 * 1000) {
    event = null;
  }
  if (event?.sent) {
    return;
  }
  if (!event?.id) {
    event = { id: crypto.randomUUID(), at: Date.now() };
  }
  const save = () => {
    try {
      sessionStorage.setItem(key, JSON.stringify(event));
    } catch {}
  };
  save();
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      const response = await fetch("/events/start", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: event.id, at: event.at }),
        keepalive: true,
      });
      if (response.ok) {
        event.sent = true;
        save();
        return;
      }
      if (response.status < 500 && response.status !== 429) {
        return;
      }
    } catch {}
    if (attempt < 2) {
      await new Promise((resolve) => setTimeout(resolve, 1000));
    }
  }
}

const tabs = document.querySelectorAll(".tab");

for (const tab of tabs) {
  tab.addEventListener("click", () => {
    for (const other of tabs) {
      const selected = other === tab;
      other.setAttribute("aria-selected", String(selected));
      document.getElementById(other.getAttribute("aria-controls")).hidden =
        !selected;
    }
  });
}

for (const button of document.querySelectorAll(".copy")) {
  const label = button.querySelector("span");
  let timer;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(button.dataset.prompt);
    } catch {
      return;
    }
    button.classList.add("copied");
    label.textContent = "Copied";
    clearTimeout(timer);
    timer = setTimeout(() => {
      button.classList.remove("copied");
      label.textContent = "Copy";
    }, 2000);
  });
}

const examples = document.querySelectorAll(".use-cases button");

for (const button of examples) {
  button.addEventListener("click", () => {
    for (const other of examples) {
      const selected = other === button;
      other.setAttribute("aria-pressed", String(selected));
      document.getElementById(other.getAttribute("aria-controls")).hidden =
        !selected;
    }
  });
}
