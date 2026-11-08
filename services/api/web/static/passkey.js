"use strict";
(() => {
  // Passkeys: buttons with data-passkey="login" sign in with one, and data-passkey="register"
  // make one (named by the data-passkey-name field beside it). Each asks the server for a
  // ceremony's options (data-options), runs it in the browser, and sends the answer back
  // (data-finish). Boxes (data-passkey-box) stay hidden in browsers without passkeys.
  if (!window.PublicKeyCredential || !navigator.credentials) return;
  for (const box of document.querySelectorAll("[data-passkey-box]")) box.hidden = false;

  // base64url to bytes and back: WebAuthn's JSON writes binary that way.
  const fromB64 = (s) => {
    const b = atob(s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "="));
    return Uint8Array.from(b, (c) => c.charCodeAt(0)).buffer;
  };
  const toB64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");

  // The options as navigator.credentials wants them, from the server's JSON.
  const creationOptions = (pk) => {
    if (PublicKeyCredential.parseCreationOptionsFromJSON) return PublicKeyCredential.parseCreationOptionsFromJSON(pk);
    return { ...pk, challenge: fromB64(pk.challenge), user: { ...pk.user, id: fromB64(pk.user.id) },
      excludeCredentials: (pk.excludeCredentials || []).map((c) => ({ ...c, id: fromB64(c.id) })) };
  };
  const requestOptions = (pk) => {
    if (PublicKeyCredential.parseRequestOptionsFromJSON) return PublicKeyCredential.parseRequestOptionsFromJSON(pk);
    return { ...pk, challenge: fromB64(pk.challenge), allowCredentials: (pk.allowCredentials || []).map((c) => ({ ...c, id: fromB64(c.id) })) };
  };

  // The credential as the server reads it (WebAuthn's JSON).
  const credentialJSON = (cred) => {
    if (cred.toJSON) return cred.toJSON();
    const r = cred.response, response = { clientDataJSON: toB64(r.clientDataJSON) };
    if (r.attestationObject) {
      response.attestationObject = toB64(r.attestationObject);
      response.transports = r.getTransports ? r.getTransports() : [];
    } else {
      response.authenticatorData = toB64(r.authenticatorData);
      response.signature = toB64(r.signature);
      if (r.userHandle) response.userHandle = toB64(r.userHandle);
    }
    return { id: cred.id, rawId: toB64(cred.rawId), type: cred.type, authenticatorAttachment: cred.authenticatorAttachment,
      clientExtensionResults: cred.getClientExtensionResults(), response };
  };

  // post sends body as JSON to url, and returns the answer, or throws its error.
  const post = async (url, body) => {
    const res = await fetch(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body || {}) });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || "That didn't work. Try again.");
    return data;
  };

  // run carries out a button's ceremony and follows where the server says to go next.
  const run = async (button) => {
    const kind = button.dataset.passkey, box = button.closest("[data-passkey-box]") || button.parentElement;
    const start = await post(button.dataset.options);
    const pk = start.options.publicKey;
    const cred = kind === "register"
      ? await navigator.credentials.create({ publicKey: creationOptions(pk) })
      : await navigator.credentials.get({ publicKey: requestOptions(pk) });
    const name = box.querySelector("[data-passkey-name]");
    const done = await post(button.dataset.finish, { ceremony: start.ceremony, credential: credentialJSON(cred),
      name: name ? name.value : "", next: button.dataset.next || "/" });
    if (done.codes) document.getElementById("enroll-codes").submit();
    else location.assign(done.redirect || "/");
  };

  document.addEventListener("click", async (e) => {
    const button = e.target.closest("[data-passkey]");
    if (!button) return;
    const box = button.closest("[data-passkey-box]") || button.parentElement, err = box.querySelector("[data-passkey-error]");
    if (err) err.hidden = true;
    button.disabled = true;
    try {
      await run(button);
    } catch (x) {
      // The browser says NotAllowedError for a cancelled prompt and for no passkey alike.
      const cancelled = x && (x.name === "NotAllowedError" || x.name === "AbortError");
      if (err) {
        err.textContent = cancelled ? "Cancelled, or no passkey was found." : x.message;
        err.hidden = false;
      }
    } finally {
      button.disabled = false;
    }
  });
})();
