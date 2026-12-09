const drawings = {
  review: <><path d="M7 4.5h12l5 5v16a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2v-19a2 2 0 0 1 2-2Z" fill="currentColor" fillOpacity=".09" /><path d="M8 4.5h10l5 5v5M18 4.5v6h5M9 12h5M9 16h4M9 20h3" /><circle cx="21" cy="21" r="6" fill="var(--elevated)" /><path d="m25.5 25.5 3 3M18.5 21l1.6 1.6 3.3-3.3" /></>,
  workflow: <><rect x="3.5" y="5" width="25" height="22" rx="5" fill="currentColor" fillOpacity=".09" /><path d="M5 11h22M8 8h.1M11 8h.1M14 8h.1" /><path d="M10 16v7m0-3c0-5 12-1 12-5" /><circle cx="10" cy="15.5" r="2" fill="var(--elevated)" /><circle cx="10" cy="24" r="2" fill="var(--elevated)" /><circle cx="22" cy="15.5" r="2" fill="var(--elevated)" /></>,
  writing: <><rect x="5" y="4" width="19" height="24" rx="3" fill="currentColor" fillOpacity=".09" /><path d="M10 4v24M3.5 10h3M3.5 16h3M3.5 22h3M14 10h6M14 14h4" /><path d="m18 23 7.7-9.5a1.6 1.6 0 0 1 2.4 2L20.3 25 17 26Z" fill="var(--elevated)" /><path d="m24 15.5 2.5 2M18 23l2.3 2" /></>,
  testing: <><path d="m16 3 11 4v9c0 6-5.5 10-11 13C10.5 26 5 22 5 16V7Z" fill="currentColor" fillOpacity=".09" /><path d="m10 16 4 4 8-9M10 7l6-2 6 2" /><circle cx="25" cy="25" r="4" fill="var(--elevated)" /><path d="M25 23v4m-2-2h4" /></>,
  research: <><path d="M4 6c4-2 8-1 12 1 4-2 8-3 12-1v19c-4-2-8-1-12 1-4-2-8-3-12-1Z" fill="currentColor" fillOpacity=".09" /><path d="M16 7v19M8 11l4 1M8 15l4 1M20 11l4-1" /><circle cx="23" cy="20" r="5" fill="var(--elevated)" /><path d="m26.5 23.5 3 3M21.5 20h3" /></>,
  browser: <><rect x="3" y="5" width="26" height="21" rx="4" fill="currentColor" fillOpacity=".09" /><path d="M3 11h26M7 8h.1M10 8h.1M13 8h.1M7 16h7M7 20h4" /><path d="m19 15 1 14 3-4 4.5 2.5 1.5-2.8-4.5-2.5 4-2Z" fill="var(--elevated)" /></>,
  automation: <><path d="M7 7h18v18H7Z" fill="currentColor" fillOpacity=".09" /><rect x="7" y="7" width="18" height="18" rx="5" /><path d="M12 3v4m8-4v4M12 25v4m8-4v4M3 12h4m-4 8h4m18-8h4m-4 8h4m-14-9-4 6h4l-1 4 6-7h-5Z" /></>,
  design: <><rect x="4" y="4" width="24" height="24" rx="6" fill="currentColor" fillOpacity=".09" /><path d="m16 8 8 8-8 8-8-8Z" fill="var(--elevated)" /><circle cx="16" cy="16" r="3" /><path d="M16 4v4m0 16v4M4 16h4m16 0h4M7 7l3 3m12 12 3 3" /></>,
};
const tones = ['sage', 'sky', 'lavender', 'peach', 'rose'];

function nameHash(name: string) {
  return [...name].reduce((value, char) => (value * 31 + char.charCodeAt(0)) >>> 0, 0);
}

export function skillTone(name: string) {
  return tones[nameHash(name) % tones.length];
}

export function SkillIcon({ name }: { name: string }) {
  const drawing = /review|lint|审查/i.test(name) ? drawings.review
    : /github|gitlab|workflow|协作/i.test(name) ? drawings.workflow
    : /writing|document|docs|文档/i.test(name) ? drawings.writing
    : /test|测试/i.test(name) ? drawings.testing
    : /research|search|研究/i.test(name) ? drawings.research
    : /browser|web|浏览/i.test(name) ? drawings.browser
    : /automation|deploy|运维/i.test(name) ? drawings.automation
    : /design|设计/i.test(name) ? drawings.design
    : <><path d="M5 6h8a5 5 0 0 1 3 1 5 5 0 0 1 3-1h8v20h-8a5 5 0 0 0-3 1 5 5 0 0 0-3-1H5Z" /><path d="M16 7v20" /></>;
  return <span className="skill-icon-tile" data-tone={skillTone(name)} aria-hidden="true"><svg width="30" height="30" viewBox="0 0 32 32" fill="none" stroke="currentColor" strokeWidth="1.35" strokeLinecap="round" strokeLinejoin="round">{drawing}</svg></span>;
}
