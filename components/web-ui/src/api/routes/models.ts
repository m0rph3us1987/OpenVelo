import { Router, Request, Response } from 'express';
import { listModelRefs } from '@/lib/db';

export const modelsRouter = Router();

// Selectable models (enabled models of enabled LLM endpoints); no secrets.
modelsRouter.get('/', (_req: Request, res: Response) => {
  try {
    res.json(listModelRefs());
  } catch (err) {
    res.status(500).json({ error: String(err) });
  }
});
