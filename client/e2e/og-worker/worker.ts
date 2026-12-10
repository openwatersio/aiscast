import image from "./card.png?inline";

const png = Uint8Array.from(atob(image.slice(image.indexOf(",") + 1)), (byte) => byte.charCodeAt(0));

export default {
  async fetch(request: Request) {
    const { layout, title } = await request.json<{ layout: string; title: string }>();
    if (request.method !== "POST" || new URL(request.url).pathname !== "/render" || layout !== "ais" || !title) {
      return new Response(null, { status: 400 });
    }
    return new Response(png, { headers: { "Content-Type": "image/png" } });
  },
};
