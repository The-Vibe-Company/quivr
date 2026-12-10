import type { ReactNode } from "react";

/**
 * Icônes de la barre latérale, reprises de Tabler Icons (MIT, tabler.io/icons) :
 * news, radar-2, antenna, chart-dots-3, search, plus, sun, moon, calendar,
 * chevron-down, chevron-up, chevrons-right, external-link, check, eye,
 * eye-off, blockquote, brain, pencil, dots, trending-up, trending-down,
 * activity, checks, stack-2, list-search et sparkles.
 * Dessinées au trait, elles prennent la couleur du texte.
 */
function Icon({ size = 22, children }: { size?: number; children: ReactNode }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth={1.6}
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {children}
    </svg>
  );
}

export const FeedIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M16 6h3a1 1 0 0 1 1 1v11a2 2 0 0 1 -4 0v-13a1 1 0 0 0 -1 -1h-10a1 1 0 0 0 -1 1v12a3 3 0 0 0 3 3h11" />
    <path d="M8 8l4 0" />
    <path d="M8 12l4 0" />
    <path d="M8 16l4 0" />
  </Icon>
);

export const AgentIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M16 18a2 2 0 0 1 2 2a2 2 0 0 1 2 -2a2 2 0 0 1 -2 -2a2 2 0 0 1 -2 2zm0 -12a2 2 0 0 1 2 2a2 2 0 0 1 2 -2a2 2 0 0 1 -2 -2a2 2 0 0 1 -2 2zm-7 12a6 6 0 0 1 6 -6a6 6 0 0 1 -6 -6a6 6 0 0 1 -6 6a6 6 0 0 1 6 6z" />
  </Icon>
);

export const AlertsIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M11 12a1 1 0 1 0 2 0a1 1 0 1 0 -2 0" />
    <path d="M15.51 15.56a5 5 0 1 0 -3.51 1.44" />
    <path d="M18.832 17.86a9 9 0 1 0 -6.832 3.14" />
    <path d="M12 12v9" />
  </Icon>
);

export const SourcesIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M20 4v8" />
    <path d="M16 4.5v7" />
    <path d="M12 5v16" />
    <path d="M8 5.5v5" />
    <path d="M4 6v4" />
    <path d="M20 8h-16" />
  </Icon>
);

export const AdminIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M3 7a2 2 0 1 0 4 0a2 2 0 1 0 -4 0" />
    <path d="M14 15a2 2 0 1 0 4 0a2 2 0 1 0 -4 0" />
    <path d="M15 6a3 3 0 1 0 6 0a3 3 0 1 0 -6 0" />
    <path d="M3 18a3 3 0 1 0 6 0a3 3 0 1 0 -6 0" />
    <path d="M9 17l5 -1.5" />
    <path d="M6.5 8.5l7.81 5.37" />
    <path d="M7 7l8 -1" />
  </Icon>
);

export const SearchIcon = ({ size = 17 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M3 10a7 7 0 1 0 14 0a7 7 0 1 0 -14 0" />
    <path d="M21 21l-6 -6" />
  </Icon>
);

export const PlusIcon = ({ size = 21 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M12 5l0 14" />
    <path d="M5 12l14 0" />
  </Icon>
);

export const SunIcon = ({ size = 20 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M12 12m-4 0a4 4 0 1 0 8 0a4 4 0 1 0 -8 0" />
    <path d="M3 12h1m8 -9v1m8 8h1m-9 8v1m-6.4 -15.4l.7 .7m12.1 -.7l-.7 .7m0 11.4l.7 .7m-12.1 -.7l-.7 .7" />
  </Icon>
);

export const MoonIcon = ({ size = 20 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M12 3c.132 0 .263 0 .393 0a7.5 7.5 0 0 0 7.92 12.446a9 9 0 1 1 -8.313 -12.454z" />
  </Icon>
);

export const CalendarIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M4 7a2 2 0 0 1 2 -2h12a2 2 0 0 1 2 2v12a2 2 0 0 1 -2 2h-12a2 2 0 0 1 -2 -2v-12z" />
    <path d="M16 3v4" />
    <path d="M8 3v4" />
    <path d="M4 11h16" />
  </Icon>
);

export const ChevronDownIcon = ({ size = 14 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M6 9l6 6l6 -6" />
  </Icon>
);

export const ChevronUpIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M6 15l6 -6l6 6" />
  </Icon>
);

export const ChevronsRightIcon = ({ size = 18 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M7 7l5 5l-5 5" />
    <path d="M13 7l5 5l-5 5" />
  </Icon>
);

export const ExternalLinkIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M12 6h-6a2 2 0 0 0 -2 2v10a2 2 0 0 0 2 2h10a2 2 0 0 0 2 -2v-6" />
    <path d="M11 13l9 -9" />
    <path d="M15 4h5v5" />
  </Icon>
);

export const CheckIcon = ({ size = 14 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M5 12l5 5l10 -10" />
  </Icon>
);

export const EyeIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M10 12a2 2 0 1 0 4 0a2 2 0 0 0 -4 0" />
    <path d="M21 12c-2.4 4 -5.4 6 -9 6c-3.6 0 -6.6 -2 -9 -6c2.4 -4 5.4 -6 9 -6c3.6 0 6.6 2 9 6" />
  </Icon>
);

export const EyeOffIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M10.585 10.587a2 2 0 0 0 2.829 2.828" />
    <path d="M16.681 16.673a8.717 8.717 0 0 1 -4.681 1.327c-3.6 0 -6.6 -2 -9 -6c1.272 -2.12 2.712 -3.678 4.32 -4.674m2.86 -1.146a9.055 9.055 0 0 1 1.82 -.18c3.6 0 6.6 2 9 6c-.666 1.11 -1.379 2.067 -2.138 2.87" />
    <path d="M3 3l18 18" />
  </Icon>
);

/** A keyword alert. */
export const KeywordsIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M6 15h15" />
    <path d="M21 19h-15" />
    <path d="M15 11h6" />
    <path d="M21 7h-6" />
    <path d="M9 9h1a1 1 0 1 1 -1 1v-2.5a2 2 0 0 1 2 -2" />
    <path d="M3 9h1a1 1 0 1 1 -1 1v-2.5a2 2 0 0 1 2 -2" />
  </Icon>
);

/** A described alert. */
export const DescribedIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M15.5 13a3.5 3.5 0 0 0 -3.5 3.5v1a3.5 3.5 0 0 0 7 0v-1.8" />
    <path d="M8.5 13a3.5 3.5 0 0 1 3.5 3.5v1a3.5 3.5 0 0 1 -7 0v-1.8" />
    <path d="M17.5 16a3.5 3.5 0 0 0 0 -7h-.5" />
    <path d="M19 9.3v-2.8a3.5 3.5 0 0 0 -7 0" />
    <path d="M6.5 16a3.5 3.5 0 0 1 0 -7h.5" />
    <path d="M5 9.3v-2.8a3.5 3.5 0 0 1 7 0v10" />
  </Icon>
);

export const PencilIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M4 20h4l10.5 -10.5a2.828 2.828 0 1 0 -4 -4l-10.5 10.5v4" />
    <path d="M13.5 6.5l4 4" />
  </Icon>
);

export const DotsIcon = ({ size = 18 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M5 12a1 1 0 1 0 2 0a1 1 0 1 0 -2 0" />
    <path d="M11 12a1 1 0 1 0 2 0a1 1 0 1 0 -2 0" />
    <path d="M17 12a1 1 0 1 0 2 0a1 1 0 1 0 -2 0" />
  </Icon>
);

export const TrendUpIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M3 17l6 -6l4 4l8 -8" />
    <path d="M14 7l7 0l0 7" />
  </Icon>
);

export const TrendDownIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M3 7l6 6l4 -4l8 8" />
    <path d="M21 10l0 7l-7 0" />
  </Icon>
);

export const ActivityIcon = ({ size = 15 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M3 12h4l3 8l4 -16l3 8h4" />
  </Icon>
);

/** "Tout marquer comme lu". */
export const ChecksIcon = ({ size = 16 }: { size?: number }) => (
  <Icon size={size}>
    <path d="M7 12l5 5l10 -10" />
    <path d="M2 12l5 5m5 -5l5 -5" />
  </Icon>
);

export const CorpusIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M12 4l-8 4l8 4l8 -4l-8 -4" />
    <path d="M4 12l8 4l8 -4" />
    <path d="M4 16l8 4l8 -4" />
  </Icon>
);

export const ExplorerIcon = ({ size }: { size?: number }) => (
  <Icon size={size}>
    <path d="M11 15a4 4 0 1 0 8 0a4 4 0 1 0 -8 0" />
    <path d="M18.5 18.5l2.5 2.5" />
    <path d="M4 6h16" />
    <path d="M4 12h4" />
    <path d="M4 18h4" />
  </Icon>
);

/**
 * Icônes d'interface du shell, reprises de Phosphor Icons (MIT, phosphoricons.com)
 * en un seul poids afin d'éviter de charger @phosphor-icons/react dans le bundle initial :
 * arrow-right (regular), feather (fill), arrow-clockwise (regular),
 * info (regular) et warning-circle (regular).
 */
function PhosphorIcon({
  size = "1em",
  className,
  children,
}: {
  size?: number | string;
  className?: string;
  children: ReactNode;
}) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 256 256"
      fill="currentColor"
      className={className}
      aria-hidden="true"
    >
      {children}
    </svg>
  );
}

export const ArrowRightIcon = ({
  size = 17,
  className,
}: {
  size?: number | string;
  className?: string;
}) => (
  <PhosphorIcon size={size} className={className}>
    <path d="M221.66,133.66l-72,72a8,8,0,0,1-11.32-11.32L196.69,136H40a8,8,0,0,1,0-16H196.69L138.34,61.66a8,8,0,0,1,11.32-11.32l72,72A8,8,0,0,1,221.66,133.66Z" />
  </PhosphorIcon>
);

export const FeatherFillIcon = ({
  size = "1em",
  className,
}: {
  size?: number | string;
  className?: string;
}) => (
  <PhosphorIcon size={size} className={className}>
    <path d="M211.84,134.81l-59.79,60.47,0,0a15.75,15.75,0,0,1-11.2,4.68H75.32L45.66,229.66a8,8,0,0,1-11.32-11.32l22.59-22.58h0L124.7,128H209A4,4,0,0,1,211.84,134.81ZM216.7,30.57a64,64,0,0,0-85.9,4.14l-9.6,9.48A4,4,0,0,0,120,47v63l55-55a8,8,0,0,1,11.31,11.31L140.71,112h88.38a4,4,0,0,0,3.56-2.16A64.08,64.08,0,0,0,216.7,30.57ZM62.83,167.23,104,126.06V70.76a4,4,0,0,0-6.81-2.84L60.69,104A15.9,15.9,0,0,0,56,115.31V164.4A4,4,0,0,0,62.83,167.23Z" />
  </PhosphorIcon>
);

export const ArrowClockwiseIcon = ({
  size = 16,
  className,
}: {
  size?: number | string;
  className?: string;
}) => (
  <PhosphorIcon size={size} className={className}>
    <path d="M240,56v48a8,8,0,0,1-8,8H184a8,8,0,0,1,0-16H211.4L184.81,71.64l-.25-.24a80,80,0,1,0-1.67,114.78,8,8,0,0,1,11,11.63A95.44,95.44,0,0,1,128,224h-1.32A96,96,0,1,1,195.75,60L224,85.8V56a8,8,0,1,1,16,0Z" />
  </PhosphorIcon>
);

export const InfoIcon = ({
  size = 22,
  className,
}: {
  size?: number | string;
  className?: string;
}) => (
  <PhosphorIcon size={size} className={className}>
    <path d="M128,24A104,104,0,1,0,232,128,104.11,104.11,0,0,0,128,24Zm0,192a88,88,0,1,1,88-88A88.1,88.1,0,0,1,128,216Zm16-40a8,8,0,0,1-8,8,16,16,0,0,1-16-16V128a8,8,0,0,1,0-16,16,16,0,0,1,16,16v40A8,8,0,0,1,144,176ZM112,84a12,12,0,1,1,12,12A12,12,0,0,1,112,84Z" />
  </PhosphorIcon>
);

export const WarningCircleIcon = ({
  size = 22,
  className,
}: {
  size?: number | string;
  className?: string;
}) => (
  <PhosphorIcon size={size} className={className}>
    <path d="M128,24A104,104,0,1,0,232,128,104.11,104.11,0,0,0,128,24Zm0,192a88,88,0,1,1,88-88A88.1,88.1,0,0,1,128,216Zm-8-80V80a8,8,0,0,1,16,0v56a8,8,0,0,1-16,0Zm20,36a12,12,0,1,1-12-12A12,12,0,0,1,140,172Z" />
  </PhosphorIcon>
);
