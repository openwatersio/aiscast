// The browser tests' stand-in for the openwaters-stations Worker, under a name of its own: the
// index openwaters.io publishes, cut down to the stations beside Coho's synthetic position at
// Port Angeles (e2e/data.ts heardFerry), with entries copied from the published file.
import index from "./stations.json" with { type: "json" };

export default {
  async fetch(request: Request) {
    if (request.method !== "GET" || new URL(request.url).pathname !== "/tides/_app/stations.json") {
      return new Response(null, { status: 404 });
    }
    return Response.json(index);
  },
};
