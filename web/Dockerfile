# Builds the static console (out/). The engine serves these files at / (OTA_WEB_DIR);
# this image only carries them, e.g. for COPY --from in the engine image.
FROM node:20-alpine AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY . .
RUN npm run build

FROM scratch
COPY --from=build /app/out /web
