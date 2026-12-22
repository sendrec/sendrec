import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { TranscriptSection } from "./TranscriptSection";
import type { Video } from "../../types/video";

const mockApiFetch = vi.fn();

vi.mock("../../api/client", () => ({
  apiFetch: (...args: unknown[]) => mockApiFetch(...args),
}));

function makeVideo(overrides: Partial<Video> = {}): Video {
  return {
    id: "video-1",
    title: "Demo",
    shareToken: "abc123defghi",
    status: "ready",
    transcriptStatus: "ready",
    summaryStatus: "none",
    documentStatus: "none",
    ...overrides,
  } as Video;
}

function createVttFile(name = "captions.vtt"): File {
  const content = "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nHello\n";
  return new File([content], name, { type: "text/vtt" });
}

function renderSection(
  overrides: Partial<Video> = {},
  isViewer = false
) {
  return render(
    <TranscriptSection
      video={makeVideo(overrides)}
      limits={{
        transcriptionEnabled: true,
        aiEnabled: true,
      } as any}
      isViewer={isViewer}
      transcriptSegments={[]}
      retranscribeLanguage="auto"
      onRetranscribeLanguageChange={() => {}}
      onVideoUpdate={() => {}}
      onRefetchVideo={async () => {}}
      onTranscriptClear={() => {}}
      onTranscriptSegmentsUpdate={() => {}}
    />
  );
}

describe("TranscriptSection document", () => {
  it("opens the document through the owner's endpoint, not the public one", async () => {
    mockApiFetch.mockReset();
    mockApiFetch.mockResolvedValueOnce({ document: "Generated text" });
    renderSection({ documentStatus: "ready", transcriptHidden: true });

    await userEvent.setup().click(screen.getByRole("button", { name: "View" }));

    expect(await screen.findByText("Generated text")).toBeInTheDocument();
    expect(mockApiFetch).toHaveBeenCalledWith("/api/videos/video-1/document");
  });
});

describe("TranscriptSection upload", () => {
  beforeEach(() => {
    mockApiFetch.mockReset();
  });

  it("renders an upload transcript control", () => {
    renderSection();
    expect(
      screen.getByRole("button", { name: /upload transcript/i })
    ).toBeInTheDocument();
  });

  it("renders the speaker name alongside the segment text", () => {
    render(
      <TranscriptSection
        video={makeVideo({ transcriptStatus: "ready" })}
        limits={{ transcriptionEnabled: true, aiEnabled: true } as any}
        isViewer={false}
        transcriptSegments={[
          { start: 0, end: 2, text: "Hello everyone", speaker: "Alice Johnson" },
          { start: 2, end: 4, text: "No speaker here" },
        ]}
        retranscribeLanguage="auto"
        onRetranscribeLanguageChange={() => {}}
        onVideoUpdate={() => {}}
        onRefetchVideo={async () => {}}
        onTranscriptClear={() => {}}
        onTranscriptSegmentsUpdate={() => {}}
      />
    );
    expect(screen.getByText("Alice Johnson")).toBeInTheDocument();
    expect(screen.getByText("Hello everyone")).toBeInTheDocument();
    expect(screen.getByText("No speaker here")).toBeInTheDocument();
  });

  it("uploads a selected .vtt file via multipart POST", async () => {
    const user = userEvent.setup();
    mockApiFetch.mockResolvedValueOnce({
      segments: [{ start: 0, end: 1, text: "Hello" }],
    });

    renderSection();

    const file = createVttFile();
    const input = screen.getByTestId("transcript-upload-input");
    await user.upload(input, file);

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith(
        "/api/videos/video-1/transcript",
        expect.objectContaining({
          method: "POST",
          body: expect.any(FormData),
        })
      );
    });

    const [, options] = mockApiFetch.mock.calls[0];
    const formData = options.body as FormData;
    expect(formData.get("file")).toBe(file);
  });

  it("shows an error toast on upload failure", async () => {
    const user = userEvent.setup();
    mockApiFetch.mockRejectedValueOnce(new Error("invalid WebVTT file"));

    renderSection();

    const file = createVttFile();
    const input = screen.getByTestId("transcript-upload-input");
    await user.upload(input, file);

    await waitFor(() => {
      expect(screen.getByText(/invalid WebVTT file/)).toBeInTheDocument();
    });
  });

  it("disables the upload button and shows uploading state during the in-flight POST", async () => {
    const user = userEvent.setup();
    let resolveUpload!: (value: {
      segments: { start: number; end: number; text: string }[];
    }) => void;
    mockApiFetch.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveUpload = resolve;
      })
    );

    renderSection();

    const file = createVttFile();
    const input = screen.getByTestId("transcript-upload-input");
    await user.upload(input, file);

    await waitFor(() => {
      expect(
        screen.getByRole("button", { name: /uploading/i })
      ).toBeDisabled();
    });
    expect(input).toBeDisabled();

    resolveUpload({ segments: [] });

    await waitFor(() => {
      expect(
        screen.getByRole("button", { name: /upload transcript/i })
      ).not.toBeDisabled();
    });
  });

  it("ignores an in-flight upload result after navigating to another video", async () => {
    const user = userEvent.setup();
    let resolveUpload!: (value: {
      segments: { start: number; end: number; text: string }[];
    }) => void;
    mockApiFetch.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveUpload = resolve;
      })
    );

    const onTranscriptSegmentsUpdate = vi.fn();
    const props = {
      limits: { transcriptionEnabled: true, aiEnabled: true } as any,
      isViewer: false,
      transcriptSegments: [],
      retranscribeLanguage: "auto",
      onRetranscribeLanguageChange: () => {},
      onVideoUpdate: () => {},
      onRefetchVideo: async () => {},
      onTranscriptClear: () => {},
      onTranscriptSegmentsUpdate,
    };

    const { rerender } = render(
      <TranscriptSection video={makeVideo({ id: "video-1" })} {...props} />
    );

    await user.upload(
      screen.getByTestId("transcript-upload-input"),
      createVttFile()
    );

    // User navigates to a different video while the upload is still pending.
    rerender(
      <TranscriptSection video={makeVideo({ id: "video-2" })} {...props} />
    );

    resolveUpload({ segments: [{ start: 0, end: 1, text: "stale" }] });

    await waitFor(() => {
      expect(mockApiFetch).toHaveBeenCalledWith(
        "/api/videos/video-1/transcript",
        expect.anything()
      );
    });
    expect(onTranscriptSegmentsUpdate).not.toHaveBeenCalled();
  });

  it("hides the upload transcript button for viewers", () => {
    renderSection({}, true);
    expect(
      screen.queryByRole("button", { name: /upload transcript/i })
    ).not.toBeInTheDocument();
  });

  it("hides the upload transcript button while transcription is processing", () => {
    renderSection({ transcriptStatus: "processing" });
    expect(
      screen.queryByRole("button", { name: /upload transcript/i })
    ).not.toBeInTheDocument();
  });
});

// With transcription off on the server the Transcribe button could only
// queue a job nothing would run. Uploading a transcript still works. Audit 1.6.
describe("TranscriptSection with transcription off", () => {
  it("offers upload but no Transcribe", () => {
    render(
      <TranscriptSection
        video={makeVideo({ transcriptStatus: "none" })}
        limits={{ transcriptionEnabled: false, aiEnabled: false } as any}
        isViewer={false}
        transcriptSegments={[]}
        retranscribeLanguage="auto"
        onRetranscribeLanguageChange={() => {}}
        onVideoUpdate={() => {}}
        onRefetchVideo={async () => {}}
        onTranscriptClear={() => {}}
        onTranscriptSegmentsUpdate={() => {}}
      />
    );
    expect(screen.queryByRole("button", { name: /^transcribe$/i })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /upload transcript/i })).toBeInTheDocument();
    expect(screen.getByText("Not available")).toBeInTheDocument();
  });
});
