// Makes button.copy-link copy the short link in its data-url. The buttons
// start out hidden, and are shown where the browser can copy.
document.addEventListener('DOMContentLoaded', function () {
  // No clipboard API outside secure contexts.
  if (!navigator.clipboard) {
    return;
  }
  for (const btn of document.querySelectorAll('button.copy-link')) {
    setUpCopy(btn);
  }
});

function setUpCopy(btn) {
  const label = btn.textContent;
  let timer = 0;
  btn.hidden = false;
  btn.addEventListener('click', async function () {
    try {
      await navigator.clipboard.writeText(btn.dataset.url);
    } catch {
      return; // The browser refused, so don't claim it was copied.
    }
    // Keep the width, so what's next to it doesn't move when the text changes.
    btn.style.minWidth = btn.offsetWidth + 'px';
    btn.textContent = btn.dataset.copied;
    clearTimeout(timer);
    timer = setTimeout(function () {
      btn.textContent = label;
    }, 2000);
  });
}
