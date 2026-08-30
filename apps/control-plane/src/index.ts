import { handle } from "./server";

const requested = Number(process.env.PORT ?? 3000);
const port = Number.isInteger(requested) && requested > 0 && requested < 65536 ? requested : 3000;

const server = Bun.serve({ port, fetch: handle });

console.log(`control-plane listening on :${server.port}`);
