// A background worker: no HTTP, it just keeps running and logs a line every few
// seconds. Deploy it as a worker: tarmac deploy --worker examples/node-worker
const every = Number(process.env.WORK_INTERVAL_SECONDS || 5) * 1000;
let jobs = 0;

console.log(`worker started (${process.env.TARMAC_SERVICE || "local"}), working every ${every / 1000}s`);

const timer = setInterval(() => {
  jobs++;
  const queue = process.env.AMQP_URL ? "the queue" : "an in-memory queue";
  console.log(`processed job #${jobs} from ${queue}`);
}, every);

// tarmac stops workers with SIGTERM: finish up and exit cleanly.
process.on("SIGTERM", () => {
  clearInterval(timer);
  console.log(`stopping after ${jobs} jobs`);
  process.exit(0);
});
