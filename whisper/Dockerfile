# whisper.cpp server with ffmpeg, built here because the published image has no arm64 build.
FROM debian:trixie-slim AS build
RUN apt-get update && apt-get install -y --no-install-recommends build-essential cmake ca-certificates \
    && rm -rf /var/lib/apt/lists/*
# The source of tag v1.9.6. The build fails if the checksum differs.
ADD --checksum=sha256:7ab15dc88022d2425ad94dcffd8abbf1b6d7018089b4e48d6b40780738e0b445 \
    https://github.com/ggml-org/whisper.cpp/archive/refs/tags/v1.9.6.tar.gz /src.tar.gz
RUN mkdir /src && tar -xzf /src.tar.gz -C /src --strip-components=1
WORKDIR /src
# Static libraries. Native CPU flags stay on: the image is built on the machine that runs it.
RUN cmake -B build -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
    && cmake --build build --target whisper-server -j"$(nproc)"

# The models. The build fails if a checksum differs.
FROM debian:trixie-slim AS models
ADD --checksum=sha256:317eb69c11673c9de1e1f0d459b253999804ec71ac4c23c17ecf5fbe24e259a1 \
    https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3-turbo-q8_0.bin /models/ggml-large-v3-turbo-q8_0.bin
ADD --checksum=sha256:2aa269b785eeb53a82983a20501ddf7c1d9c48e33ab63a41391ac6c9f7fb6987 \
    https://huggingface.co/ggml-org/whisper-vad/resolve/main/ggml-silero-v6.2.0.bin /models/ggml-silero-v6.2.0.bin

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg libgomp1 curl \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /src/build/bin/whisper-server /usr/local/bin/whisper-server
COPY --from=models /models /models
COPY entrypoint.sh /entrypoint.sh
# Comes before /usr/bin in PATH: it limits the input length and cleans /tmp on failure.
COPY --chmod=0755 ffmpeg /usr/local/bin/ffmpeg
RUN chmod 0755 /entrypoint.sh /usr/local/bin/whisper-server && chmod -R a+rX /models
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/entrypoint.sh"]
