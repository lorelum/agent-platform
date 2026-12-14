import {
  ArrowClockwise,
  ArrowLeft,
  ArrowRight,
  ArrowSquareOut,
  Bell,
  BookBookmark,
  CaretDown,
  Check,
  CheckCircle,
  CircleNotch,
  ClockCounterClockwise,
  Code,
  ComputerTower,
  Copy,
  CubeFocus,
  Desktop,
  DotsThree,
  DownloadSimple,
  Eye,
  EyeSlash,
  FadersHorizontal,
  FileText,
  FolderSimple,
  Funnel,
  GitFork,
  Globe,
  Graph,
  IdentificationBadge,
  Info,
  Key,
  Lightning,
  List,
  MagnifyingGlass,
  MinusCircle,
  Moon,
  Package,
  PauseCircle,
  PencilSimple,
  PlayCircle,
  PlugsConnected,
  Plus,
  Power,
  Queue,
  Robot,
  Scroll,
  SealCheck,
  ShieldCheck,
  SidebarSimple,
  SignOut,
  Sparkle,
  Sun,
  TerminalWindow,
  Trash,
  UploadSimple,
  UsersThree,
  WarningCircle,
  Wrench,
  X,
  XCircle,
} from '@phosphor-icons/react';
import type { IconWeight } from '@phosphor-icons/react';

export const ICONS = {
  agent: Robot,
  alert: WarningCircle,
  'arrow-left': ArrowLeft,
  'arrow-right': ArrowRight,
  bell: Bell,
  check: Check,
  'check-circle': CheckCircle,
  'chevron-down': CaretDown,
  code: Code,
  copy: Copy,
  derive: GitFork,
  desktop: Desktop,
  dots: DotsThree,
  download: DownloadSimple,
  edit: PencilSimple,
  external: ArrowSquareOut,
  eye: Eye,
  'eye-slash': EyeSlash,
  file: FileText,
  filter: Funnel,
  folder: FolderSimple,
  globe: Globe,
  history: ClockCounterClockwise,
  info: Info,
  instructions: Scroll,
  jobs: Queue,
  key: Key,
  layers: CubeFocus,
  lightning: Lightning,
  'log-out': SignOut,
  mcp: PlugsConnected,
  menu: List,
  minus: MinusCircle,
  moon: Moon,
  network: Graph,
  'official-agent': SealCheck,
  package: Package,
  pause: PauseCircle,
  play: PlayCircle,
  plus: Plus,
  power: Power,
  refresh: ArrowClockwise,
  search: MagnifyingGlass,
  server: ComputerTower,
  settings: FadersHorizontal,
  shield: ShieldCheck,
  'sidebar-left': SidebarSimple,
  'sidebar-right': SidebarSimple,
  skill: BookBookmark,
  sparkle: Sparkle,
  spinner: CircleNotch,
  sun: Sun,
  terminal: TerminalWindow,
  tool: Wrench,
  trash: Trash,
  upload: UploadSimple,
  user: IdentificationBadge,
  users: UsersThree,
  x: X,
  'x-circle': XCircle,
} as const;

export type IconName = keyof typeof ICONS;

export function Icon({
  name,
  size = 16,
  weight = 'regular',
  className = '',
}: {
  name: IconName;
  size?: number;
  weight?: IconWeight;
  className?: string;
}) {
  const Component = ICONS[name];
  return (
    <Component
      size={size}
      weight={weight}
      mirrored={name === 'sidebar-right'}
      className={`icon ${className}`.trim()}
      aria-hidden="true"
    />
  );
}

export function BrandMark({ size = 18 }: { size?: number }) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      width={size}
      height={size}
      viewBox="0 0 256 256"
      fill="currentColor"
      aria-hidden="true"
    >
      <g transform="translate(-55 -41) scale(1.44)">
        <path d="M126,149 110,166 117,188 137,188 138,187 134,177 134,174 129,161Z" />
        <path d="M95,145 97,145 94,146 88,159 87,164 104,164 113,154 112,155 110,154 92,154 91,153Z" />
        <path d="M112,107 110,138 123,138 122,137 118,107 118,112 117,113 112,111Z" />
        <path d="M129,77 129,138 131,138 149,119 149,97Z" />
        <path d="M194,75 182,70 175,70 174,69 130,69 150,89 176,89 183,92 188,97 190,102 189,113 182,121 177,123 156,123 133,147 134,154 139,169 140,164 148,164 149,166 149,144 150,143 179,143 194,137 204,127 209,116 210,102 208,93 204,85Z" />
        <path d="M114,70 104,70 103,69 93,69 52,168 49,173 44,188 65,188Z" />
      </g>
    </svg>
  );
}
