import {
  CheckCircle,
  CircleDashed,
  Clock,
  MinusCircle,
  Moon,
  PauseCircle,
  WarningCircle,
} from "@phosphor-icons/react";
import type { DisplayState } from "../../lib/connectors";

export { displayState, type DisplayState } from "../../lib/connectors";

const STATES: Record<
  DisplayState,
  { label: string; Icon: typeof CheckCircle; tone: string }
> = {
  active: { label: "Actif", Icon: CheckCircle, tone: "ok" },
  silent: { label: "Silencieux", Icon: Moon, tone: "quiet" },
  access_error: { label: "Accès refusé", Icon: WarningCircle, tone: "error" },
  credential_expiring: {
    label: "Identifiant bientôt expiré",
    Icon: Clock,
    tone: "warn",
  },
  disabled: { label: "Désactivé", Icon: MinusCircle, tone: "quiet" },
  paused: { label: "En pause", Icon: PauseCircle, tone: "quiet" },
  failing: { label: "En échec", Icon: WarningCircle, tone: "error" },
  starting: { label: "Premier relevé…", Icon: CircleDashed, tone: "quiet" },
};

export const healthLabel = (state: string) =>
  STATES[state as DisplayState]?.label || state;

/** Health state as icon plus text, never colour alone. */
export function HealthBadge({ state }: { state: string }) {
  const s = STATES[state as DisplayState] || {
    label: state,
    Icon: WarningCircle,
    tone: "quiet",
  };
  return (
    <span className="health-badge" data-tone={s.tone} data-state={state}>
      <s.Icon size={14} weight="bold" aria-hidden="true" />
      {s.label}
    </span>
  );
}
