import type { ReactElement, ReactNode } from 'react';
import { Tooltip as BaseTooltip } from '@base-ui/react/tooltip';

export function Tooltip({
  content,
  children,
  side = 'top',
  align = 'center',
  delay = 140,
}: {
  content: ReactNode;
  children: ReactElement;
  side?: 'top' | 'bottom' | 'left' | 'right';
  align?: 'start' | 'center' | 'end';
  delay?: number;
}) {
  return (
    <BaseTooltip.Root>
      <BaseTooltip.Trigger delay={delay} closeOnClick={false} render={children} />
      <BaseTooltip.Portal>
        <BaseTooltip.Positioner
          side={side}
          align={align}
          sideOffset={8}
          collisionPadding={12}
          className="tooltip-positioner"
        >
          <BaseTooltip.Popup className="tooltip-popup">
            <BaseTooltip.Arrow className="tooltip-arrow">
              <svg width="14" height="7" viewBox="0 0 14 7" aria-hidden="true">
                <path d="M0 7 L7 0.5 L14 7 Z" className="tooltip-arrow-fill" />
                <path d="M0.7 6.6 L7 0.8 L13.3 6.6" fill="none" className="tooltip-arrow-stroke" />
              </svg>
            </BaseTooltip.Arrow>
            {content}
          </BaseTooltip.Popup>
        </BaseTooltip.Positioner>
      </BaseTooltip.Portal>
    </BaseTooltip.Root>
  );
}
