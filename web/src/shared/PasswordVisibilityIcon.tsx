export function PasswordVisibilityIcon({ visible, size = 16 }: { visible: boolean; size?: number }) {
  return <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
    {visible ? <>
      <path d="m4 4 16 16M9.8 6.3A11 11 0 0 1 12 6c5.5 0 10 6 10 6a21 21 0 0 1-3.2 3.4M6.2 7.8A23 23 0 0 0 2 12s4.5 6 10 6a11 11 0 0 0 5.1-1.4" />
    </> : <>
      <path d="M2 12s4.5-6 10-6 10 6 10 6-4.5 6-10 6S2 12 2 12Z" />
      <circle cx="12" cy="12" r="2.5" />
    </>}
  </svg>;
}
