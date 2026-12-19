import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { KeyRound, LogOut, MessageSquare, ShieldCheck } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { RoleBadge, Txt } from "../ui";
import { useAuth } from "../auth/useAuth";
import { api } from "../api/client";
import { EDITION_LABELS, licenseDate, useLicense } from "../license/useLicense";
import { useThemePreference, type ThemePreference } from "../theme/theme";
import { ChatConnectorDialog } from "./ChatConnectorDialog";
import { ApiTokensDialog } from "./ApiTokensDialog";
import { useConnectorInfo } from "./connectorInfo";

const THEMES: { id: ThemePreference; label: string }[] = [
  { id: "light", label: "Light" },
  { id: "dark", label: "Dark" },
  { id: "system", label: "System" },
];

/**
 * The account control in the top-right corner, beside the notification bell.
 *
 * The shell states who you are and which role you hold in the context bar,
 * where it is always readable. Everything that would repeat that — the address,
 * the full role list — lives in here instead, along with Sign out, so the same
 * three facts are not printed twice on one screen.
 *
 * Sign out is behind a disclosure on purpose: it is one click from ending the
 * session, and a bare icon next to the bell is easy to hit by accident.
 *
 * The panel is portalled to <body> and positioned with fixed coordinates
 * rather than being absolutely positioned next to the trigger. Its container,
 * .mvx-context-bar, sets overflow-x: auto — and a box that clips on one axis
 * clips on both — so an absolutely positioned panel was cut off at the bar's
 * 48px edge. It still had a bounding box, so it looked open to code and to
 * Playwright, but document.elementFromPoint over it returned the page behind:
 * every click went straight through. The bell escapes this by using Drawer,
 * which is its own overlay.
 *
 * The theme switch lives here too: it is a per-person setting, and this is
 * the one menu every role opens — which is also why the chat connector's
 * connection details (ChatGPT, Claude) open from here.
 */
function initialsOf(name: string, email: string): string {
  const source = name.trim() || email.trim();
  if (!source) return "?";
  const words = source.split(/[\s.@_-]+/).filter(Boolean);
  if (words.length >= 2) return (words[0][0] + words[1][0]).toUpperCase();
  return source.slice(0, 2).toUpperCase();
}

export function UserMenu() {
  const { logout, signInSettings } = useAuth();
  const { data: me } = useQuery({ queryKey: ["me"], queryFn: api.getMe });
  const license = useLicense();
  const [theme, setTheme] = useThemePreference();
  const { data: connector } = useConnectorInfo();
  const [connectorOpen, setConnectorOpen] = useState(false);
  const [tokensOpen, setTokensOpen] = useState(false);
  const [open, setOpen] = useState(false);
  const [style, setStyle] = useState<React.CSSProperties>({});
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popoverRef = useRef<HTMLDivElement>(null);

  const place = useCallback(() => {
    const t = triggerRef.current?.getBoundingClientRect();
    if (!t) return;
    // Right-aligned to the trigger, clamped so a narrow viewport cannot push
    // the panel off the left edge.
    setStyle({ top: t.bottom + 6, left: Math.max(8, t.right - 248) });
  }, []);

  useLayoutEffect(() => {
    if (open) place();
  }, [open, place]);

  useEffect(() => {
    if (!open) return;
    // Fixed coordinates go stale the moment anything moves underneath them.
    const onMove = () => place();
    // Dismissal has to cover both routes out: clicking elsewhere and pressing
    // Escape. The panel lives outside this component's DOM subtree now, so an
    // outside-click test has to consult it directly.
    const onDown = (e: MouseEvent) => {
      const target = e.target as Node;
      if (triggerRef.current?.contains(target) || popoverRef.current?.contains(target)) return;
      setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    window.addEventListener("resize", onMove);
    window.addEventListener("scroll", onMove, true);
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("resize", onMove);
      window.removeEventListener("scroll", onMove, true);
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [open, place]);

  // Read defensively: this sits in the shell of every console, so an
  // unexpected body must not throw during render and take the nav with it.
  const roles = Array.isArray(me?.roles) ? [...new Set(me.roles)] : [];
  const name = me?.display_name ?? "";
  const email = me?.email ?? "";

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className="mvx-user-menu__trigger"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={name || email ? `Account: ${name || email}` : "Account"}
        onClick={() => setOpen((v) => !v)}
      >
        {initialsOf(name, email)}
      </button>

      {open && createPortal(
        <div ref={popoverRef} className="mvx-user-menu__popover" role="menu" style={style}>
          {(name || email) && (
            <div className="mvx-user-menu__identity">
              {name && <div className="mvx-user-menu__name">{name}</div>}
              {email && <div className="mvx-user-menu__email">{email}</div>}
              {roles.length > 0 && (
                <div className="mvx-user-menu__roles">
                  {roles.map((r) => <RoleBadge key={r} role={r} />)}
                </div>
              )}
              {/* The edition is deployment-wide, not per person, but the
                  account menu is the one place every role opens. */}
              <div className="mvx-user-menu__edition" data-testid="edition">
                {EDITION_LABELS[license.edition]} Edition
                <Txt>{license.state === "expired" ? " · license expired"
                  : license.state === "invalid" ? " · license invalid"
                  : license.renewal_due ? ` · license expires ${licenseDate(license.expires_at)}`
                  : ""}</Txt>
              </div>
            </div>
          )}
          {/* Styled as the SegmentedControl, but as menu radio items: this
              panel is a role="menu", whose items must be menu items. */}
          <div className="mvx-user-menu__theme">
            <span className="mvx-user-menu__theme-label" id="mvx-user-menu-theme">Theme</span>
            <div className="mvx-segmented" role="group" aria-labelledby="mvx-user-menu-theme">
              {THEMES.map((t) => (
                <button
                  key={t.id}
                  type="button"
                  role="menuitemradio"
                  aria-checked={theme === t.id}
                  className={["mvx-segmented__button", theme === t.id ? "mvx-segmented__button--active" : ""].filter(Boolean).join(" ")}
                  onClick={() => setTheme(t.id)}
                >
                  {t.label}
                </button>
              ))}
            </div>
          </div>
          {connector?.enabled && (
            <button
              type="button"
              role="menuitem"
              className="mvx-user-menu__action"
              onClick={() => {
                setOpen(false);
                setConnectorOpen(true);
              }}
            >
              <MessageSquare size={14} aria-hidden="true" />
              Connect ChatGPT or Claude
            </button>
          )}
          <button
            type="button"
            role="menuitem"
            className="mvx-user-menu__action"
            onClick={() => {
              setOpen(false);
              setTokensOpen(true);
            }}
          >
            <KeyRound size={14} aria-hidden="true" />
            API tokens
          </button>
          {/* A tab of its own: this one may hold unsaved entries. */}
          {signInSettings && (
            <a
              role="menuitem"
              className="mvx-user-menu__action"
              href={signInSettings}
              target="_blank"
              rel="noreferrer"
              onClick={() => setOpen(false)}
            >
              <ShieldCheck size={14} aria-hidden="true" />
              Password and two-step sign-in
            </a>
          )}
          <button
            type="button"
            role="menuitem"
            className="mvx-user-menu__action"
            onClick={() => {
              setOpen(false);
              logout();
            }}
          >
            <LogOut size={14} aria-hidden="true" />
            Sign out
          </button>
        </div>,
        document.body,
      )}
      <ChatConnectorDialog open={connectorOpen} onClose={() => setConnectorOpen(false)} />
      <ApiTokensDialog open={tokensOpen} onClose={() => setTokensOpen(false)} />
    </>
  );
}
