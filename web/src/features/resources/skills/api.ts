import type { Schemas } from '@/api/client';
import { authedFetch, readJson } from '@/api/client';

export async function listSkills(): Promise<Schemas['SkillList']> {
  return readJson(await authedFetch('/v1/skills'));
}

export async function listSkillTemplates(): Promise<Schemas['SkillTemplateList']> {
  return readJson(await authedFetch('/v1/skill-templates'));
}
