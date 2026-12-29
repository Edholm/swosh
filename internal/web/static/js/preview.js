document.addEventListener("DOMContentLoaded", function () {
  const url = new URL(window.location.href);
  const redirect = url.searchParams.get('redirect');
  const isMobile = window.matchMedia("only screen and (max-width: 750px)").matches;

  if (redirect !== "false" && isMobile) {
    window.location = getSwishUrl();
  }

  setUpCopy(document.getElementById("copy-btn"));
});

// setUpCopy makes btn copy the short link, without the ?redirect=false that
// this page may have been opened with.
function setUpCopy(btn) {
  // No clipboard API outside secure contexts.
  if (!navigator.clipboard) {
    return;
  }
  const label = btn.textContent;
  let timer = 0;
  btn.hidden = false;
  btn.addEventListener("click", async function () {
    try {
      await navigator.clipboard.writeText(btn.dataset.url);
    } catch {
      return; // The browser refused, so don't claim it was copied.
    }
    // Keep the width, so the buttons don't move when the text changes.
    btn.style.minWidth = btn.offsetWidth + "px";
    btn.textContent = btn.dataset.copied;
    clearTimeout(timer);
    timer = setTimeout(function () {
      btn.textContent = label;
    }, 2000);
  });
}

function getSwishUrl() {
  const swishBtn = document.getElementById("openSwish");
  return swishBtn.getAttribute("href");
}
