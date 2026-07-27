# syntax=docker/dockerfile:1.7

FROM node:22.22.2-alpine3.23

ENV CI=true \
    NODE_ENV=production
WORKDIR /code

COPY package.json package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci

COPY . ./
RUN npm run build

USER node
EXPOSE 3500
CMD ["npm", "run", "prod"]
