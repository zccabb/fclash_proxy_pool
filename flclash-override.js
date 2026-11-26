// Paste into a FlClash override script and attach it to the active profile.
const main = (config) => {
  const listeners = Array.isArray(config.listeners) ? config.listeners : [];
  config.listeners = listeners.filter(
    (listener) => listener && listener.name !== "proxy-rotator-upstream"
  );
  config.listeners.push({
    name: "proxy-rotator-upstream",
    type: "mixed",
    listen: "127.0.0.1",
    port: 17890,
    proxy: "Proxy",
    users: [],
  });
  return config;
};
