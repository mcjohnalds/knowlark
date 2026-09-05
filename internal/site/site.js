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

const button = document.querySelector(".copy");

if (button) {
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
