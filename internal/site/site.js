const getStarted = document.getElementById("get-started");

if (getStarted) {
  if (!window.rdt) {
    window.rdt = function () {
      window.rdt.sendEvent
        ? window.rdt.sendEvent.apply(window.rdt, arguments)
        : window.rdt.callQueue.push(arguments);
    };
    window.rdt.callQueue = [];
    const pixel = document.createElement("script");
    pixel.async = true;
    pixel.src =
      "https://www.redditstatic.com/ads/pixel.js?pixel_id=a2_jmxq80al8ovh";
    document.head.appendChild(pixel);
  }
  window.rdt("init", "a2_jmxq80al8ovh");
  window.rdt("track", "PageVisit");
  getStarted.addEventListener("click", () => {
    // Opening the quick start guide is a content view, not a signup.
    window.rdt("track", "ViewContent");
  });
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
