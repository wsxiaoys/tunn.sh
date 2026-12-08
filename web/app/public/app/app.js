(() => {
  const hash = window.location.hash || "";
  const params = new URLSearchParams(hash.replace(/^#/, ""));
  const hasToken = Boolean(params.get("t"));
  const isPairPath = window.location.pathname === "/pair" || window.location.pathname === "/pair/";

  const ua = navigator.userAgent || "";
  const isIOS = /iPhone|iPad|iPod/i.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
  const isAndroid = /Android/i.test(ua);

  const iosBtn = document.getElementById("btn-ios");
  const androidBtn = document.getElementById("btn-android");

  if (isAndroid && androidBtn && iosBtn) {
    iosBtn.classList.remove("btn-primary");
    androidBtn.classList.add("btn-primary");
  }

  // Show the pairing banner on /pair or whenever a #t= token is present.
  const banner = document.getElementById("pair-banner");
  if (banner && (isPairPath || hasToken)) {
    banner.hidden = false;

    const primaryInstall = document.getElementById("pair-install");
    if (primaryInstall) {
      if (isAndroid && androidBtn) {
        primaryInstall.textContent = "Download Android APK ↓";
        primaryInstall.setAttribute("href", androidBtn.getAttribute("href") || "#download");
        primaryInstall.setAttribute("rel", "noopener noreferrer");
      } else if (isIOS && iosBtn) {
        primaryInstall.textContent = "Join iOS TestFlight →";
        primaryInstall.setAttribute("href", iosBtn.getAttribute("href") || "#download");
        primaryInstall.setAttribute("target", "_blank");
        primaryInstall.setAttribute("rel", "noopener noreferrer");
      } else {
        primaryInstall.textContent = "Get the app ↓";
        primaryInstall.setAttribute("href", "#download");
      }
    }

    const copyBtn = document.getElementById("pair-copy");
    if (copyBtn) {
      copyBtn.addEventListener("click", async () => {
        const prev = copyBtn.textContent;
        try {
          await navigator.clipboard.writeText(window.location.href);
          copyBtn.textContent = "Copied pairing link";
        } catch {
          copyBtn.textContent = "Copy from address bar";
        }
        window.setTimeout(() => {
          copyBtn.textContent = prev;
        }, 2200);
      });
    }
  }

  // Click-to-zoom lightbox for screenshots.
  const lightbox = document.getElementById("lightbox");
  const lightboxImg = document.getElementById("lightbox-img");
  if (lightbox && lightboxImg && typeof lightbox.showModal === "function") {
    for (const trigger of document.querySelectorAll("[data-zoom]")) {
      trigger.addEventListener("click", () => {
        const src = trigger.getAttribute("data-zoom");
        const img = trigger.querySelector("img");
        if (!src) return;
        lightboxImg.src = src;
        lightboxImg.alt = img ? img.alt : "";
        lightbox.showModal();
      });
    }
    lightbox.addEventListener("click", () => lightbox.close());
  }
})();
